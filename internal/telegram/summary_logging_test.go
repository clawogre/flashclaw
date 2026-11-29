package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestServeReasoningSummaryLog(t *testing.T) {
	const (
		token       = "100:summary-log-test-token"
		question    = "summary-log private question"
		answer      = "summary-log private final answer"
		first       = "first-summary-marker"
		second      = "next-summary-marker"
		description = "summary-log private API description"
		messageID   = 143085
	)

	for _, tc := range []struct {
		name                     string
		segments                 int
		level                    zapcore.Level
		sendOutcome, editOutcome string
	}{
		{"no summary", 0, zap.InfoLevel, "not_attempted", "not_attempted"},
		{"initial send times out", 1, zap.WarnLevel, "timeout", "not_attempted"},
		{"initial send rejected", 1, zap.WarnLevel, "api_error", "not_attempted"},
		{"initial send has no message ID", 1, zap.WarnLevel, "invalid_response", "not_attempted"},
		// More reports arrive than can be displayed; the count is of input reports.
		{"edit rejected", reasoningSummaryMaxLines + 2, zap.WarnLevel, "sent", "api_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			calls := make(chan reasoningSummaryWireCall, 8)
			firstSend := make(chan struct{}, 1)
			finalReply := make(chan struct{}, 1)
			reject := func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": description})
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, _ := strings.CutPrefix(r.URL.Path, "/bot"+token+"/")
				w.Header().Set("Content-Type", "application/json")
				switch method {
				case "setMessageReaction", "sendChatAction":
					_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
					return
				case "sendMessage", "editMessageText", "sendRichMessage":
					if err := r.ParseMultipartForm(1 << 16); err != nil {
						t.Errorf("parse Telegram form: %v", err)
						http.Error(w, "bad form", http.StatusBadRequest)
						return
					}
					defer r.MultipartForm.RemoveAll()
					select {
					case calls <- reasoningSummaryWireCall{method, r.MultipartForm.Value}:
					default:
						t.Error("too many Telegram message calls")
					}
				default:
					t.Errorf("unexpected Telegram method %q", method)
					http.NotFound(w, r)
					return
				}
				if method == "editMessageText" {
					reject(w)
					return
				}
				if method == "sendRichMessage" {
					if got := testRichMarkdown(t, r.FormValue("rich_message")); got != answer {
						t.Errorf("final reply = %q, want %q", got, answer)
					}
					if _, err := io.WriteString(w, reasoningSummaryTestOK); err != nil {
						t.Errorf("write final Telegram response: %v", err)
					}
					select {
					case finalReply <- struct{}{}:
					default:
					}
					return
				}
				select {
				case firstSend <- struct{}{}:
				default:
				}
				switch tc.sendOutcome {
				case "timeout":
					// Only the summary stalls. Its request deadline must beat
					// this response. Bound the wait if the client never cancels.
					select {
					case <-r.Context().Done():
						return
					case <-time.After(reasoningSummaryRequestTimeout + 500*time.Millisecond):
					}
				case "api_error":
					reject(w)
					return
				case "invalid_response":
					_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
					return
				}
				_, _ = io.WriteString(w, reasoningSummaryTestOK)
			}))
			defer srv.Close()
			b, err := bot.New(token, bot.WithSkipGetMe(), bot.WithServerURL(srv.URL), bot.WithHTTPClient(2*time.Second, srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			model := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				conversation.ReportReasoningSummary(ctx, "")
				if tc.segments > 0 {
					conversation.ReportReasoningSummary(ctx, first)
					// Wait until the first request is in flight so the edit
					// cannot be coalesced into that send.
					select {
					case <-firstSend:
					case <-ctx.Done():
						return "", ctx.Err()
					}
					for i := 1; i < tc.segments; i++ {
						conversation.ReportReasoningSummary(ctx, second)
					}
				}
				return answer, nil
			})
			history := summaryTurnHistory{make(chan conversation.Turn, 1)}
			queue := make(chan incoming, 1)
			queue <- incoming{messageID: messageID, text: question}
			core, logs := observer.New(zap.DebugLevel)
			done := make(chan struct{})
			go func() {
				defer close(done)
				serve(ctx, b, reasoningSummaryTestTopic, queue, model, history, zap.New(core))
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			select {
			case <-finalReply:
			case <-ctx.Done():
				t.Fatal("no successful final reply reached Telegram")
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("Telegram worker did not shut down")
			}

			if tc.segments > 0 {
				if got := nextReasoningSummaryCall(t, calls, "sendMessage").Get("text"); got != reasoningSummaryHeader+"\n"+first {
					t.Errorf("initial summary text = %q", got)
				}
			}
			if tc.editOutcome != "not_attempted" {
				edit := nextReasoningSummaryCall(t, calls, "editMessageText")
				if edit.Get("message_id") != "815" || !strings.Contains(edit.Get("text"), second) {
					t.Errorf("summary edit = %v", edit)
				}
			}
			reply := nextReasoningSummaryCall(t, calls, "sendRichMessage")
			var params models.ReplyParameters
			if err := json.Unmarshal([]byte(reply.Get("reply_parameters")), &params); err != nil {
				t.Fatal(err)
			}
			if testRichMarkdown(t, reply.Get("rich_message")) != answer || reply.Get("chat_id") != strconv.FormatInt(reasoningSummaryTestTopic.ChatID, 10) ||
				reply.Get("message_thread_id") != strconv.Itoa(reasoningSummaryTestTopic.ThreadID) || params.MessageID != messageID {
				t.Errorf("final reply = %v; reply parameters = %+v", reply, params)
			}
			select {
			case extra := <-calls:
				t.Errorf("unexpected extra Telegram message call: %+v", extra)
			default:
			}

			entries := logs.FilterMessage("Telegram reasoning summary").All()
			if len(entries) != 1 {
				t.Fatalf("got %d Telegram reasoning summary events, want 1: %+v", len(entries), logs.All())
			}
			entry := entries[0]
			if entry.Level != tc.level {
				t.Errorf("summary level = %s, want %s", entry.Level, tc.level)
			}
			fields := entry.ContextMap()
			if id, ok := fields["turn_id"].(string); !ok || strings.TrimSpace(id) == "" {
				t.Errorf("turn_id = %#v, want nonempty opaque string", fields["turn_id"])
			}
			if fields["segments_received"] != int64(tc.segments) || fields["send_outcome"] != tc.sendOutcome || fields["edit_outcome"] != tc.editOutcome {
				t.Errorf("summary fields = %#v; want segments_received=%d send_outcome=%q edit_outcome=%q",
					fields, tc.segments, tc.sendOutcome, tc.editOutcome)
			}
			for _, logged := range logs.All() {
				text := fmt.Sprint(logged.Message, logged.ContextMap())
				for _, secret := range []string{token, question, answer, first, second, description, strconv.Itoa(messageID), strconv.FormatInt(reasoningSummaryTestTopic.ChatID, 10)} {
					if strings.Contains(text, secret) {
						t.Errorf("Telegram log included sensitive data %q: %s", secret, text)
					}
				}
			}
		})
	}
}
