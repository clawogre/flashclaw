package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/artifact"
	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

type finalReplyTransport func(*http.Request) (*http.Response, error)

func (f finalReplyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSendFinalReply(t *testing.T) {
	const (
		serverURL = "https://bot-api.invalid"
		token     = "123:final-reply-test"
		chatID    = int64(-1001234567890)
		success   = `{"ok":true,"result":{"message_id":900}}`
		badReply  = `{"ok":false,"error_code":400,"description":"Bad Request: can't parse rich content: private body"}`
	)
	reply := "**Results**\n\n| Item | Count |\n| --- | ---: |\n" + strings.Repeat("| Apples 😀 | 2 |\n", 2400) + "完整结束"
	for _, tc := range []struct {
		name         string
		status       int
		body         string
		noThread     bool
		transportErr error
		wantErr      bool
	}{
		{name: "rich Markdown and table", status: 200, body: success},
		{name: "general topic omits thread", status: 200, body: success, noThread: true},
		{name: "explicit bad request", status: 400, body: badReply, wantErr: true},
		{name: "explicit unsupported method", status: 404, body: `{"ok":false,"error_code":404,"description":"Not Found: method not found"}`, wantErr: true},
		{name: "ambiguous generic not found", status: 404, body: `{"ok":false,"error_code":404,"description":"Not Found"}`, wantErr: true},
		{name: "missing chat is not unsupported", status: 404, body: `{"ok":false,"error_code":404,"description":"Not Found: chat not found"}`, wantErr: true},
		{name: "unauthorized", status: 401, body: `{"ok":false,"error_code":401,"description":"Unauthorized"}`, wantErr: true},
		{name: "forbidden", status: 403, body: `{"ok":false,"error_code":403,"description":"Forbidden"}`, wantErr: true},
		{name: "rate limited", status: 429, body: `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`, wantErr: true},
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
				assert.True(t, ok, "unexpected Bot API URL: %s", r.URL)
				assert.Equal(t, http.MethodPost, r.Method, "Bot API request method")
				if err := r.ParseMultipartForm(1 << 16); !assert.NoError(t, err, "parse Bot API form") {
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
				assert.False(t, form.Has("reply_parameters"), "formal reply used quote metadata")
				assert.False(t, form.Has("parse_mode"), "%s set parse_mode", method)
				status, body := tc.status, tc.body
				switch method {
				case "sendRichMessage":
					var rich map[string]any
					if assert.NoError(t, json.Unmarshal([]byte(form.Get("rich_message")), &rich), "decode rich_message") {
						assert.Equal(t, map[string]any{"markdown": reply}, rich, "rich_message must contain only the original Markdown")
					}
					assert.False(t, form.Has("text"), "rich request set text")
					if tc.transportErr != nil {
						return nil, tc.transportErr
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
			_, err = sendFinalReply(t.Context(), b, key, reply, logger)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			wantCalls := []string{"sendRichMessage"}
			assert.Zero(t, logs.Len(), "body send does not log raw response")
			assert.Equal(t, wantCalls, calls, "Bot API method sequence")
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
		rejected       bool
		contextCommand bool
		wantAccepted   bool
	}{
		{name: "omitted topic is compatible", result: confirmed, wantAccepted: true},
		{name: "matching topic", result: `{"message_id":900,"message_thread_id":42,"chat":{"id":-1001234}}`, wantAccepted: true},
		{name: "no result ID", result: missingID},
		{name: "wrong topic", result: `{"message_id":900,"message_thread_id":43,"is_topic_message":true}`},
		{name: "wrong chat", result: `{"message_id":900,"chat":{"id":-1001235}}`},
		{name: "rejection with delivered error notice", result: confirmed, rejected: true},
		{name: "rejection with unconfirmed error notice", result: missingID, rejected: true},
		{name: "unconfirmed context reply", result: missingID, contextCommand: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
				calls = append(calls, method)
				if method == "sendRichMessage" && tc.rejected {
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
			} else if !tc.wantAccepted {
				wantCalls = append(wantCalls, "sendMessage")
			}
			accepted := deliverTurn(t.Context(), b, key, kind, finalReply{text: "sample reply"}, nil, "turn-fixture", zap.New(core))
			assert.Equal(t, tc.wantAccepted, accepted, "Telegram delivery accepted")
			assert.Equal(t, wantCalls, calls, "no resend after uncertain results")
			acked := logs.FilterMessage("Telegram reply acknowledged")
			unconfirmed := logs.FilterMessage("Telegram reply unconfirmed")
			if tc.wantAccepted {
				assert.Equal(t, 1, acked.Len(), "acknowledged replies")
				assert.Zero(t, unconfirmed.Len(), "unconfirmed replies")
			} else {
				assert.Zero(t, acked.Len(), "acknowledged replies")
				if tc.rejected {
					assert.Equal(t, 1, logs.FilterMessage("Telegram reply failed").Len())
				} else {
					assert.Equal(t, 1, unconfirmed.FilterField(zap.String("outcome", "invalid_response")).Len())
				}
			}
			for _, entry := range logs.All() {
				fields, _ := json.Marshal(entry.ContextMap())
				assert.NotContains(t, entry.Message+string(fields), "private receipt fixture", "log exposed receipt contents")
			}
		})
	}
}

func TestFinalReplyFileLogSeparatesAttemptAndRejection(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx = servicelog.WithTurn(servicelog.WithLogger(ctx, daily.Logger()), "final-fixture")
	key := conversation.Key{ChatID: -1001234, ThreadID: 42}
	const payload = "private synthetic final reply"
	b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
		if method == "sendRichMessage" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"bad request"}`)
			return
		}
		assert.Equal(t, "sendMessage", method)
		telegramOK(w, json.RawMessage(`{"message_id":900,"message_thread_id":43,"is_topic_message":true,"text":"private receipt contents"}`))
	})...)
	require.NoError(t, err)
	_, err = sendFinalReply(ctx, b, key, payload, zap.NewNop())
	require.ErrorIs(t, err, bot.ErrorBadRequest)
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var rows []map[string]any
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), payload)
		assert.NotContains(t, string(data), "private receipt contents")
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			msg, _ := row["msg"].(string)
			if strings.HasPrefix(msg, "Telegram final reply ") {
				assert.Equal(t, "final-fixture", row["turn_id"])
				rows = append(rows, row)
			}
		}
	}
	require.Len(t, rows, 3)
	assert.Equal(t, "submitted", rows[0]["outcome"])
	assert.Equal(t, "attempted", rows[1]["outcome"])
	assert.Equal(t, "rejected", rows[2]["outcome"])
	assert.Equal(t, "api_error", rows[2]["reason"])
	assert.Equal(t, float64(42), rows[2]["thread_id"])
}

func TestFinalReplyFileLogDistinguishesQueueAndRequestCancellation(t *testing.T) {
	for name, queued := range map[string]bool{"queued": true, "at SDK": false} {
		t.Run(name, func(t *testing.T) {
			key := conversation.Key{ChatID: -100, ThreadID: 42}
			rows := canceledTelegramFileEvents(t, queued, key.ChatID, "Telegram final reply delivery", "sendRichMessage", func(ctx context.Context, b *bot.Bot) error {
				_, err := sendFinalReply(ctx, b, key, "fixture", zap.NewNop())
				return err
			})
			assertCanceledTelegramFileEvents(t, queued, "canceled", rows)
		})
	}
}

func TestFinalReplyRetryUsesLastHTTPAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := conversation.Key{ChatID: -1001234, ThreadID: 42}
		var calls []string
		b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
			calls = append(calls, method)
			checkAttachmentTopic(t, method, r, key)
			w := httptest.NewRecorder()
			switch len(calls) {
			case 1:
				assert.Equal(t, "sendRichMessage", method)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"ok":false,"error_code":429,"description":"earlier throttle fixture","parameters":{"retry_after":1}}`)
			case 2:
				assert.Equal(t, "sendRichMessage", method)
				return nil, context.DeadlineExceeded
			case 3:
				assert.Equal(t, "sendMessage", method)
				text := r.FormValue("text")
				assert.Contains(t, text, "Telegram 未确认正文送达")
				assert.NotContains(t, text, "earlier throttle fixture")
				telegramOK(w, models.Message{ID: 101, Chat: models.Chat{ID: key.ChatID}, MessageThreadID: key.ThreadID, IsTopicMessage: true})
			}
			return w.Result(), nil
		})
		core, logs := observer.New(zap.DebugLevel)
		logger := zap.New(core)
		ctx := servicelog.WithLogger(t.Context(), logger)
		assert.False(t, deliverTurn(ctx, b, key, "answer", finalReply{text: "fixture final"}, nil, "retry-fixture", logger))
		assert.Equal(t, []string{"sendRichMessage", "sendRichMessage", "sendMessage"}, calls)
		entries := logs.FilterMessage("Telegram final reply delivery").FilterField(zap.String("delivery_status", "unconfirmed")).All()
		require.Len(t, entries, 1)
		assert.EqualValues(t, 2, entries[0].ContextMap()["attempt_count"])
		assert.NotContains(t, entries[0].ContextMap(), "http_status")
	})
}

func TestFinalReplyReportsIndependentAttachmentOutcome(t *testing.T) {
	for _, kind := range []string{"document", "photo"} {
		t.Run(kind, func(t *testing.T) {
			key := conversation.Key{ChatID: -1001234, ThreadID: 42}
			name, data := "fixture.txt", "fixture document"
			if kind == "photo" {
				name = "fixture.png"
				_, data = testAttachmentPhotos(t)
			}
			media := attachmentTestWorkspace(t, map[string]string{name: data})
			var calls []string
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				calls = append(calls, method)
				checkAttachmentTopic(t, method, r, key)
				w := httptest.NewRecorder()
				if method == "sendRichMessage" && kind == "document" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"fixture rejected"}`)
					return w.Result(), nil
				}
				if method == "sendMessage" {
					text := r.FormValue("text")
					if kind == "document" {
						assert.Contains(t, text, "Telegram 拒绝发送正文")
						assert.Contains(t, text, "附件未发送")
						assert.Contains(t, text, "fixture rejected")
					} else {
						assert.Equal(t, attachmentUnconfirmedNotice, text)
						assert.NotContains(t, text, "正文")
					}
				}
				telegramOK(w, models.Message{ID: 101, Chat: models.Chat{ID: key.ChatID}, MessageThreadID: key.ThreadID, IsTopicMessage: true})
				return w.Result(), nil
			})
			core, logs := observer.New(zap.DebugLevel)
			logger := zap.New(core)
			ctx := servicelog.WithLogger(t.Context(), logger)
			reply := finalReply{text: "fixture final", media: media, attachments: []artifact.Directive{{Kind: kind, Path: "media/outbound/" + name}}}
			assert.False(t, deliverTurn(ctx, b, key, "answer", reply, nil, "attachment-fixture", logger))
			assert.Equal(t, []string{"sendRichMessage", "sendMessage"}, calls)
			if kind == "photo" {
				assert.Equal(t, 1, logs.FilterMessage("Telegram final reply delivery").FilterField(zap.String("outcome", "acknowledged")).Len())
				assert.Equal(t, 1, logs.FilterMessage("Telegram attachment batch").FilterField(zap.String("reason", "photo_blocks_missing")).Len())
				assert.Zero(t, logs.FilterMessage("Telegram final reply delivery failed").Len())
			}
		})
	}
}

func TestTelegramBadGatewayDoesNotExposeSuccessfulReceipt(t *testing.T) {
	const private = "private receipt content fixture"
	const receiptPrefix = `{"ok":true,"result":{"message_id":900,"chat":{"id":-1001234},"message_thread_id":42,"text":"`
	const receiptSuffix = `"}}`
	const gatewayError = "  upstream gateway unavailable fixture\n"
	for _, tc := range []struct {
		name, body string
		wantError  bool
	}{
		{name: "success-shaped receipt", body: receiptPrefix + private + receiptSuffix},
		{name: "success-shaped receipt large enough for TXT", body: receiptPrefix + strings.Repeat(private, 500) + receiptSuffix},
		{name: "actual gateway error", body: gatewayError, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := conversation.Key{ChatID: -1001234, ThreadID: 42}
			var calls []string
			b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				calls = append(calls, method)
				checkAttachmentTopic(t, method, r, key)
				switch method {
				case "sendRichMessage":
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, tc.body)
				case "sendMessage":
					text := r.FormValue("text")
					assert.Contains(t, text, "Telegram 未确认正文送达")
					assert.NotContains(t, text, private)
					if tc.wantError {
						assert.Contains(t, text, "原始错误：\n"+gatewayError+"\n\n发生时间：")
					} else {
						assert.NotContains(t, text, "原始错误")
					}
					telegramOK(w, json.RawMessage(`{"message_id":901,"chat":{"id":-1001234},"message_thread_id":42}`))
				default:
					t.Errorf("unexpected dispatch of diagnostic attachment or replay: %s", method)
				}
			})...)
			require.NoError(t, err)
			core, logs := observer.New(zap.DebugLevel)
			logger := zap.New(core)
			ctx := servicelog.WithLogger(t.Context(), logger)
			assert.False(t, deliverTurn(ctx, b, key, "answer", finalReply{text: "test answer"}, nil, "turn-fixture", logger))
			assert.Equal(t, []string{"sendRichMessage", "sendMessage"}, calls)
			entries := logs.FilterMessage("Telegram final reply delivery").FilterField(zap.String("delivery_status", "unconfirmed")).All()
			require.Len(t, entries, 1)
			assert.EqualValues(t, 502, entries[0].ContextMap()["http_status"])
		})
	}
}
