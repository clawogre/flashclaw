package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"go.uber.org/zap"
)

type replyStatusTransport func(*http.Request) (*http.Response, error)

func (f replyStatusTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type replyStatusResponse struct {
	io.Reader
	onClose func()
}

func (r replyStatusResponse) Close() error {
	r.onClose()
	return nil
}

type replyStatusHistory struct{}

func (replyStatusHistory) Recent(ctx context.Context, _ conversation.Key, _ int) ([]conversation.Turn, error) {
	return nil, ctx.Err()
}

func (replyStatusHistory) Append(ctx context.Context, _ conversation.Key, _ conversation.Turn) error {
	return ctx.Err()
}

func TestServeReplyStatus(t *testing.T) {
	const (
		chatID    int64 = -1001234567890
		messageID       = 314
		token           = "123:reply-status-test"
		serverURL       = "https://bot-api.invalid"
	)
	for _, tc := range []struct {
		name      string
		thread    int
		statusErr bool
	}{
		{name: "forum topic", thread: 42},
		{name: "General omits thread"},
		{name: "status API errors do not prevent reply", thread: 42, statusErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			type call struct {
				method string
				form   url.Values
			}
			calls := make(chan call, 8)
			var reactionFinished atomic.Bool
			client := &http.Client{Transport: replyStatusTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				if err := r.Context().Err(); err != nil {
					return nil, err
				}
				method, ok := strings.CutPrefix(r.URL.String(), serverURL+"/bot"+token+"/")
				if !ok || r.Method != http.MethodPost {
					t.Errorf("unexpected Bot API request: %s %s", r.Method, r.URL)
					return nil, errors.New("unexpected Bot API request")
				}
				if err := r.ParseMultipartForm(1 << 16); err != nil {
					t.Errorf("parse %s form: %v", method, err)
					return nil, err
				}
				defer r.MultipartForm.RemoveAll()
				status, body := http.StatusOK, `{"ok":true,"result":true}`
				switch method {
				case "setMessageReaction", "sendChatAction":
				case "sendRichMessage":
					body = `{"ok":true,"result":{"message_id":900}}`
				default:
					t.Errorf("unexpected Bot API method: %s", method)
					return nil, errors.New("unexpected Bot API method")
				}
				if tc.statusErr && method != "sendRichMessage" {
					status, body = http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"mock status rejection"}`
				}
				// Signal after the SDK reads the response, including the API-error case.
				return &http.Response{StatusCode: status, Body: replyStatusResponse{strings.NewReader(body), func() {
					if method == "setMessageReaction" {
						reactionFinished.Store(true)
					}
					select {
					case calls <- call{method, r.MultipartForm.Value}:
					case <-r.Context().Done():
					}
				}}}, nil
			})}
			b, err := bot.New(token, bot.WithSkipGetMe(), bot.WithServerURL(serverURL), bot.WithHTTPClient(time.Second, client))
			if err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			processing := make(chan struct{})
			model := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				if !reactionFinished.Load() {
					t.Error("model started before the reaction request finished")
				}
				close(processing)
				select {
				case <-release:
					return "model answer", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			})
			queue := make(chan incoming, 1)
			queue <- incoming{messageID: messageID, text: "question"}
			done := make(chan struct{})
			go func() {
				defer close(done)
				serve(ctx, b, conversation.Key{ChatID: chatID, ThreadID: tc.thread}, queue, model, replyStatusHistory{}, zap.NewNop())
			}()
			defer func() {
				cancel()
				select {
				case <-done:
					select {
					case extra := <-calls:
						t.Errorf("unexpected extra Bot API call: %s", extra.method)
					default:
					}
				case <-time.After(time.Second):
					t.Error("serve did not stop")
				}
			}()

			next := func(method string) url.Values {
				t.Helper()
				select {
				case got := <-calls:
					if got.method != method {
						t.Fatalf("Bot API method = %s, want %s", got.method, method)
					}
					if got.form.Get("chat_id") != strconv.FormatInt(chatID, 10) {
						t.Errorf("%s chat_id = %q, want %d", method, got.form.Get("chat_id"), chatID)
					}
					return got.form
				case <-ctx.Done():
					t.Fatalf("timed out waiting for %s: %v", method, ctx.Err())
					return nil
				}
			}
			checkThread := func(form url.Values) {
				t.Helper()
				got := form.Get("message_thread_id")
				if tc.thread == 0 && form.Has("message_thread_id") || tc.thread != 0 && got != strconv.Itoa(tc.thread) {
					t.Errorf("message_thread_id = %q (present: %t), want %d (omit if zero)", got, form.Has("message_thread_id"), tc.thread)
				}
			}

			reaction := next("setMessageReaction")
			if got := reaction.Get("message_id"); got != strconv.Itoa(messageID) {
				t.Errorf("reaction message_id = %q, want %d", got, messageID)
			}
			var emojis []struct {
				Type  string `json:"type"`
				Emoji string `json:"emoji"`
			}
			if raw := reaction.Get("reaction"); json.Unmarshal([]byte(raw), &emojis) != nil || len(emojis) != 1 || emojis[0].Type != "emoji" || emojis[0].Emoji != "⚡" {
				t.Errorf("reaction = %q, want exactly one ⚡ emoji", raw)
			}

			select {
			case <-processing:
			case <-ctx.Done():
				t.Fatal("model did not start")
			}
			typing := next("sendChatAction")
			if got := typing.Get("action"); got != "typing" {
				t.Errorf("action = %q, want typing", got)
			}
			checkThread(typing)
			close(release)

			reply := next("sendRichMessage")
			checkThread(reply)
			if got := testRichMarkdown(t, reply.Get("rich_message")); got != "model answer" {
				t.Errorf("reply text = %q, want model answer", got)
			}
			var params struct {
				ID int `json:"message_id"`
			}
			if raw := reply.Get("reply_parameters"); json.Unmarshal([]byte(raw), &params) != nil || params.ID != messageID {
				t.Errorf("reply_parameters = %q, want message_id %d", raw, messageID)
			}
		})
	}
}
