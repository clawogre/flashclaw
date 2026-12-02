package telegram

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestManualCompactionReceiptWithGroupPacer(t *testing.T) {
	const summary = "short summary"
	key := conversation.Key{ChatID: -1002020, ThreadID: 42}
	for _, tc := range []struct {
		name        string
		used        int
		uncertain   string
		failSummary bool
		wantCalls   []string
	}{
		{name: "initial send paced", used: groupProgressQuota, wantCalls: []string{"receipt"}},
		{name: "completion edit paced", used: groupProgressQuota - 1, wantCalls: []string{"start", "receipt"}},
		{name: "edit acknowledged", wantCalls: []string{"start", "edit"}},
		{name: "initial send uncertain", uncertain: "send", wantCalls: []string{"start"}},
		{name: "edit uncertain", uncertain: "edit", wantCalls: []string{"start", "edit"}},
		{name: "summary failed with progress paced", used: groupProgressQuota, failSummary: true, wantCalls: []string{"error"}},
		{name: "all slots used", used: groupMessageQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openContextTestStore(t)
			seed := conversation.Turn{User: strings.Repeat("An older decision. ", 100), Assistant: "Recorded."}
			appendContextTestTurns(t, store, key, seed)
			before, _ := loadContextTestTurns(t, store, key)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(withMessagePacer(t.Context(), true), time.Minute)
				defer cancel()
				for range tc.used {
					if err := paceTelegramMessage(ctx, false); err != nil {
						t.Fatal(err)
					}
				}
				startSent := make(chan struct{}, 1)
				core, logs := observer.New(zap.WarnLevel)
				var calls []string
				opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
					text := r.FormValue("text")
					if r.FormValue("chat_id") != fmt.Sprint(key.ChatID) {
						t.Errorf("unexpected chat: %v", r.Form)
					}
					if method == "sendMessage" && r.FormValue("message_thread_id") != fmt.Sprint(key.ThreadID) {
						t.Errorf("wrong topic: %v", r.Form)
					}
					switch {
					case method == "sendMessage" && strings.Contains(text, "正在压缩上下文") && !strings.Contains(text, "压缩完成"):
						calls = append(calls, "start")
						startSent <- struct{}{}
						if tc.uncertain == "send" {
							telegramOK(w, models.Message{})
							return
						}
					case method == "editMessageText" && strings.Contains(text, "上下文压缩完成"):
						calls = append(calls, "edit")
						if r.FormValue("message_id") != "50" {
							t.Errorf("edit did not use the progress message ID: %v", r.Form)
						}
						if tc.uncertain == "edit" {
							_, _ = w.Write([]byte("invalid result after edit"))
							return
						}
					case method == "sendMessage" && strings.HasPrefix(text, "📁 上下文压缩完成 "):
						calls = append(calls, "receipt")
						if r.FormValue("entities") != "" {
							t.Errorf("fallback must be a plain command reply: %v", r.Form)
						}
					case method == "sendMessage" && tc.failSummary:
						calls = append(calls, "error")
						if want := loggedTurnErrorNotice(t, logs, "上下文压缩请求超出了上下文或请求大小限制，本次压缩未生效。", "compaction_input_too_large"); text != want {
							t.Errorf("unexpected error notice: %q", text)
						}
					default:
						t.Errorf("unexpected request: %s %q", method, text)
					}
					telegramOK(w, models.Message{ID: 50})
				})
				b, err := bot.New(contextTestToken, opts...)
				if err != nil {
					t.Fatal(err)
				}
				model := contextTestModel{summarize: func(ctx context.Context, _ string) (string, error) {
					if tc.used < groupProgressQuota {
						select {
						case <-startSent:
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}
					if tc.failSummary {
						return "", conversation.ErrCompactionInputTooLarge
					}
					return summary, nil
				}}
				if serveContextCommand(ctx, b, key, conversation.New(model, store, key), commandCompact, zap.New(core)) {
					t.Error("compaction reset the session")
				}
				if !slices.Equal(calls, tc.wantCalls) {
					t.Errorf("calls = %v, want %v", calls, tc.wantCalls)
				}
			})
			after, archive := loadContextTestTurns(t, store, key)
			if tc.failSummary {
				if after != before {
					t.Fatalf("failed compaction changed state: %+v", after)
				}
			} else if after.Summary != summary || after.ThroughID != before.LastID || after.LastID != before.LastID {
				t.Fatalf("compaction was not committed: %+v", after)
			}
			checkContextTestArchive(t, archive, []conversation.Turn{seed})
		})
	}
}
