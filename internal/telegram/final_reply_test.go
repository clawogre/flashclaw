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

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

type finalReplyTransport func(*http.Request) (*http.Response, error)

func (f finalReplyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSendFinalReply(t *testing.T) {
	const (
		serverURL = "https://bot-api.invalid"
		token     = "123:final-reply-test"
		chatID    = int64(-1001234567890)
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
		{name: "success with empty message", status: 200, body: `{"ok":true,"result":{}}`, wantErr: true},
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
				if form.Has("reply_parameters") {
					t.Errorf("formal reply used quote metadata: %q", form.Get("reply_parameters"))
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
			require.NoError(t, err)
			core, logs := observer.New(zap.WarnLevel)
			logger := zap.New(core).With(zap.String("turn_id", "test"))
			if _, err := sendFinalReply(t.Context(), b, key, reply, logger); (err != nil) != tc.wantErr {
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

func TestDeliverTurnRequiresTelegramReceipt(t *testing.T) {
	const (
		confirmed = `{"message_id":900}`
		missingID = `{"message_id":0,"text":"private receipt fixture"}`
	)
	for _, tc := range []struct {
		name, result   string
		plainFallback  bool
		contextCommand bool
		wantAccepted   bool
	}{
		{name: "omitted topic is compatible", result: confirmed, wantAccepted: true},
		{name: "matching topic", result: `{"message_id":900,"message_thread_id":42,"chat":{"id":-1001234}}`, wantAccepted: true},
		{name: "no result ID", result: missingID},
		{name: "wrong topic", result: `{"message_id":900,"message_thread_id":43,"is_topic_message":true}`},
		{name: "wrong chat", result: `{"message_id":900,"chat":{"id":-1001235}}`},
		{name: "confirmed fallback", result: confirmed, plainFallback: true, wantAccepted: true},
		{name: "unconfirmed fallback", result: missingID, plainFallback: true},
		{name: "unconfirmed context reply", result: missingID, contextCommand: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
				calls = append(calls, method)
				if method == "sendRichMessage" && tc.plainFallback {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"bad request"}`)
					return
				}
				telegramOK(w, json.RawMessage(tc.result))
			})...)
			require.NoError(t, err)
			core, logs := observer.New(zap.InfoLevel)
			key := conversation.Key{ChatID: -1001234, ThreadID: 42}
			kind := "answer"
			wantCalls := []string{"sendRichMessage"}
			if tc.contextCommand {
				kind, wantCalls = "context_command", []string{"sendMessage"}
			} else if tc.plainFallback {
				wantCalls = append(wantCalls, "sendMessage")
			}
			if got := deliverTurn(t.Context(), b, key, kind, finalReply{text: "sample reply"}, nil, "turn-fixture", zap.New(core)); got != tc.wantAccepted {
				t.Errorf("deliverTurn = %t, want %t", got, tc.wantAccepted)
			}
			if !slices.Equal(calls, wantCalls) {
				t.Errorf("Bot API methods = %v, want %v (no resend after uncertain results)", calls, wantCalls)
			}
			acked := logs.FilterMessage("Telegram reply acknowledged")
			unconfirmed := logs.FilterMessage("Telegram reply unconfirmed")
			if tc.wantAccepted {
				if acked.Len() != 1 || unconfirmed.Len() != 0 {
					t.Errorf("acknowledged=%d unconfirmed=%d, want 1/0", acked.Len(), unconfirmed.Len())
				}
			} else if acked.Len() != 0 || unconfirmed.FilterField(zap.String("outcome", "invalid_response")).Len() != 1 {
				t.Errorf("acknowledged=%d unconfirmed=%v, want one invalid_response warning and no acknowledgment", acked.Len(), unconfirmed.All())
			}
			for _, entry := range logs.All() {
				fields, _ := json.Marshal(entry.ContextMap())
				assert.NotContains(t, entry.Message+string(fields), "private receipt fixture", "log exposed receipt contents")
			}
		})
	}
}
