package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type finalReplyTransport func(*http.Request) (*http.Response, error)

func (f finalReplyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSendFinalReply(t *testing.T) {
	const (
		serverURL = "https://bot-api.invalid"
		token     = "123:final-reply-test"
		chatID    = int64(-1001234567890)
		original  = 314
		reply     = "**Results**\n\n| Item | Count |\n| --- | ---: |\n| Apples | 2 |\n"
		success   = `{"ok":true,"result":{"message_id":900}}`
		badReply  = `{"ok":false,"error_code":400,"description":"Bad Request: can't parse rich content: private body"}`
	)
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		noThread      bool
		transportErr  error
		fallback      string
		fallbackFails bool
		wantErr       bool
	}{
		{name: "rich Markdown and table", status: 200, body: success},
		{name: "general topic omits thread", status: 200, body: success, noThread: true},
		{name: "explicit bad request", status: 400, body: badReply, fallback: "bad_request"},
		{name: "explicit unsupported method", status: 404, body: `{"ok":false,"error_code":404,"description":"Not Found: method not found"}`, fallback: "method_unsupported"},
		{name: "plain fallback fails once", status: 400, body: badReply, fallback: "bad_request", fallbackFails: true, wantErr: true},
		{name: "ambiguous generic not found", status: 404, body: `{"ok":false,"error_code":404,"description":"Not Found"}`, wantErr: true},
		{name: "missing chat is not unsupported", status: 404, body: `{"ok":false,"error_code":404,"description":"Not Found: chat not found"}`, wantErr: true},
		{name: "unauthorized", status: 401, body: `{"ok":false,"error_code":401,"description":"Unauthorized"}`, wantErr: true},
		{name: "forbidden", status: 403, body: `{"ok":false,"error_code":403,"description":"Forbidden"}`, wantErr: true},
		{name: "rate limited", status: 429, body: `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`, wantErr: true},
		{name: "ambiguous server failure", status: 500, body: `{"ok":false,"error_code":500,"description":"Internal Server Error"}`, wantErr: true},
		{name: "non-Telegram bad request", status: 400, body: "<html>Bad Request</html>", wantErr: true},
		{name: "malformed success result", status: 200, body: `{"ok":true,"result":"unexpected","error_code":400}`, wantErr: true},
		{name: "success with empty message", status: 200, body: `{"ok":true,"result":{}}`},
		{name: "timeout after request", transportErr: context.DeadlineExceeded, wantErr: true},
		{name: "transport error wrapping API sentinel", transportErr: bot.ErrorBadRequest, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := conversation.Key{ChatID: chatID, ThreadID: 42}
			if tc.noThread {
				key.ThreadID = 0
			}
			var calls []string
			client := &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				method, ok := strings.CutPrefix(r.URL.String(), serverURL+"/bot"+token+"/")
				if !ok || r.Method != http.MethodPost {
					t.Errorf("unexpected Bot API request: %s %s", r.Method, r.URL)
				}
				if err := r.ParseMultipartForm(1 << 16); err != nil {
					t.Errorf("parse Bot API form: %v", err)
					return nil, err
				}
				defer r.MultipartForm.RemoveAll()
				calls = append(calls, method)
				form := url.Values(r.MultipartForm.Value)
				if got := form["chat_id"]; !slices.Equal(got, []string{strconv.FormatInt(key.ChatID, 10)}) {
					t.Errorf("%s chat_id = %q, want %d", method, got, key.ChatID)
				}
				var wantThread []string
				if key.ThreadID != 0 {
					wantThread = []string{strconv.Itoa(key.ThreadID)}
				}
				if got := form["message_thread_id"]; !slices.Equal(got, wantThread) {
					t.Errorf("%s message_thread_id = %q, want %q", method, got, wantThread)
				}
				var replyTo models.ReplyParameters
				if raw := form.Get("reply_parameters"); json.Unmarshal([]byte(raw), &replyTo) != nil || replyTo.MessageID != original {
					t.Errorf("%s reply_parameters = %q, want message_id %d", method, raw, original)
				}
				if form.Has("parse_mode") {
					t.Errorf("%s unexpectedly set parse_mode", method)
				}
				status, body := tc.status, tc.body
				switch method {
				case "sendRichMessage":
					var rich map[string]any
					if raw := form.Get("rich_message"); json.Unmarshal([]byte(raw), &rich) != nil || len(rich) != 1 || rich["markdown"] != reply {
						t.Errorf("rich_message = %q, want only the original Markdown", raw)
					}
					if form.Has("text") {
						t.Error("rich request unexpectedly set text")
					}
					if tc.transportErr != nil {
						return nil, tc.transportErr
					}
				case "sendMessage":
					if got := form.Get("text"); got != reply {
						t.Errorf("plain text = %q, want original %q", got, reply)
					}
					if form.Has("rich_message") {
						t.Error("plain request unexpectedly set rich_message")
					}
					status, body = http.StatusOK, success
					if tc.fallbackFails {
						status, body = http.StatusBadRequest, badReply
					}
				default:
					return nil, errors.New("unexpected Bot API method")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			b, err := bot.New(token, bot.WithSkipGetMe(), bot.WithServerURL(serverURL), bot.WithHTTPClient(time.Second, client))
			if err != nil {
				t.Fatal(err)
			}
			core, logs := observer.New(zap.WarnLevel)
			logger := zap.New(core).With(zap.String("turn_id", "test"))
			if err := sendFinalReply(t.Context(), b, key, original, reply, logger); (err != nil) != tc.wantErr {
				t.Errorf("sendFinalReply error = %v, want error %t", err, tc.wantErr)
			}
			wantCalls := []string{"sendRichMessage"}
			if tc.fallback != "" {
				wantCalls = append(wantCalls, "sendMessage")
				entries := logs.All()
				if len(entries) != 1 {
					t.Errorf("fallback logged %d entries, want 1", len(entries))
				} else if fields := entries[0].ContextMap(); len(fields) != 2 || fields["reason"] != tc.fallback || fields["turn_id"] != "test" || strings.Contains(entries[0].Message, "private body") {
					t.Errorf("unexpected fallback log: %q %v", entries[0].Message, fields)
				}
			} else if logs.Len() != 0 {
				t.Error("unexpected fallback log")
			}
			if !slices.Equal(calls, wantCalls) {
				t.Errorf("Bot API methods = %v, want %v", calls, wantCalls)
			}
		})
	}
}
