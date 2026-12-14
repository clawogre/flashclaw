package telegram

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

func recoveryFixture(progress conversation.RecoveryProgress) (*conversation.Recovery, *conversation.RecoveryProgress) {
	pending := progress.MessageID != ""
	return &conversation.Recovery{
		Claim: func(context.Context) (conversation.RecoveryProgress, bool, error) {
			claimed := pending
			pending = false
			return progress, claimed, nil
		},
		Save: func(_ context.Context, receipt conversation.RecoveryProgress) error {
			if receipt.MessageID != "" {
				progress = receipt
			}
			pending = true
			return nil
		},
		RecordProgress: func(_ context.Context, receipt conversation.RecoveryProgress) error {
			progress = receipt
			return nil
		},
	}, &progress
}

func TestRecoveryWorkerWaitsForSupplementAndKeepsCommandQueued(t *testing.T) {
	for _, tc := range []struct{ backend, version string }{
		{backend: "openai", version: "v26.12.43"}, // Same-version restart.
		{backend: "codex", version: "v26.12.44"},  // Cross-version upgrade.
	} {
		t.Run(tc.backend, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				key := tickerTestKey
				store := openTestTopic(t, key).History
				id, err := store.BeginTurn(t.Context(), key, conversation.RestartEvent)
				require.NoError(t, err)
				require.NoError(t, store.FinishTurn(t.Context(), key, id, "prior answer"))
				ctx, requests, provider := tickerTestModel(t, tc.backend)
				ctx, cancel := context.WithCancel(WithBuildVersion(ctx, tc.version))
				ctx = withTopicTickers(ctx, store, key, func() time.Time { return tickerTestStart })
				const earlier = "08:00:00 🔴 服务正在退出（v26.12.43）…"
				greenLine := "08:00:00 🟢 服务已经重启（" + tc.version + "）"
				state, _ := recoveryFixture(conversation.RecoveryProgress{MessageID: "505", Text: earlier})
				ready := make(chan struct{})
				ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{state: state, ready: ready, authorized: func(context.Context) bool { return true }})
				outputs := make(chan contextTestOutput, 12)
				edits := make(chan string, 1)
				opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
					if method == "editMessageText" && r.FormValue("message_id") == "505" {
						edits <- testProgressText(t, r.MultipartForm.Value)
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"message to edit not found"}`))
						return
					}
					contextTestReply(t, w, r, method, outputs)
				})
				b, err := bot.New(contextTestToken, opts...)
				require.NoError(t, err)
				queue := newTopicInbox()
				done := make(chan struct{})
				go func() {
					defer close(done)
					serve(ctx, b, key, queue, provider, store, zap.NewNop(), nil, nil)
				}()
				defer func() { cancel(); <-done }()
				synctest.Wait()
				assert.Empty(t, requests)
				assert.Empty(t, outputs)
				close(ready)
				assert.Equal(t, earlier+"\n"+greenLine, waitTicker(t, ctx, edits))
				green := waitTicker(t, ctx, outputs)
				assert.Equal(t, "sendRichMessage", green.method)
				assert.Equal(t, greenLine, testProgressText(t, green.form))
				assert.Equal(t, strconv.Itoa(key.ThreadID), green.form.Get("message_thread_id"))

				first := waitTicker(t, ctx, requests)
				restartRole := "system"
				if tc.backend == "codex" {
					restartRole = "developer"
				}
				want := []tickerTestItem{
					{kind: "user", text: conversation.RestartEvent},
					{kind: "assistant", text: "prior answer"},
					{kind: restartRole, text: "FlashClaw 发生重启，请继续未完成的任务。当前 FlashClaw 进程版本：" + tc.version},
				}
				require.Equal(t, want, first.items)
				startWaitFor(t, first, "supplement", "{}")
				synctest.Wait()
				require.Empty(t, requests, "wait_for has not received input")
				require.True(t, queue.enqueue(incoming{text: "new same-topic detail", directText: true}))
				second := waitTicker(t, ctx, requests)
				want = append(want, tickerTestItem{"call", "supplement", "wait_for"},
					tickerTestItem{"result", "supplement", `{"reason":"follow_up"}`},
					tickerTestItem{kind: "user", text: "new same-topic detail"})
				require.Equal(t, want, second.items)
				startWaitFor(t, second, "command", "{}")
				synctest.Wait()
				require.True(t, queue.enqueue(incoming{command: commandNew, text: "/new"}))
				third := waitTicker(t, ctx, requests)
				want = append(want, tickerTestItem{"call", "command", "wait_for"},
					tickerTestItem{"result", "command", `{"reason":"command"}`})
				require.Equal(t, want, third.items)
				require.True(t, third.tools["manage_ticker"])
				require.False(t, third.tools["exec_shell"])
				third.reply <- tickerTestResponse{calls: []tickerTestCall{{"recovery-list", "manage_ticker", `{"action":"list"}`}}}
				fourth := waitTicker(t, ctx, requests)
				require.JSONEq(t, `{"tickers":[]}`, shellFixtureToolResult(t, fourth, "recovery-list"))
				fourth.reply <- tickerTestResponse{text: "recovered answer"}

				var delivered []string
				for len(delivered) < 2 {
					out := waitTicker(t, ctx, outputs)
					switch {
					case isRichReply(out):
						delivered = append(delivered, testRichMarkdown(t, out.form.Get("rich_message")))
					case out.form.Get("text") == "已开启新对话。":
						delivered = append(delivered, out.form.Get("text"))
					}
				}
				assert.Equal(t, []string{"recovered answer", "已开启新对话。"}, delivered)
				_, rows := loadContextTestTurns(t, store, key)
				require.Len(t, rows, 2)
				assert.Equal(t, "Historical FlashClaw restart (platform event).\n\nnew same-topic detail", rows[1].User)
				assert.Equal(t, "recovered answer", rows[1].Assistant)
				assert.Empty(t, requests)
			})
		})
	}
}

func TestRecoveryWorkerExecutesManagedShellInOriginalTopic(t *testing.T) {
	key := tickerTestKey
	lane := openTestTopic(t, key)
	ctx, requests, provider := tickerTestModel(t, "openai")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var jobs sqlite.ChannelJobs
	jobs.Bind(lane)
	shells := tools.NewScopedBackgroundShells(ctx, &jobs, []int64{key.ChatID}, false, t.TempDir(), zap.NewNop(), nil)
	defer shells.Close()
	ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)
	state, _ := recoveryFixture(conversation.RecoveryProgress{MessageID: "505", Text: "fixture shutdown"})
	ready := make(chan struct{})
	close(ready)
	ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{state: state, ready: ready, authorized: func(context.Context) bool { return true }})
	outputs := make(chan contextTestOutput, 12)
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		contextTestReply(t, w, r, method, outputs)
	})
	b, err := bot.New(contextTestToken, opts...)
	require.NoError(t, err)
	queue := newTopicInbox()
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(ctx, b, key, queue, provider, lane.History, zap.NewNop(), nil, nil)
	}()
	defer func() { cancel(); <-done }()
	first := waitTicker(t, ctx, requests)
	require.True(t, first.tools["exec_shell"])
	const command = `{"description":"Verify restart fixture","command":"printf 'scoped Telegram restart'"}`
	first.reply <- tickerTestResponse{calls: []tickerTestCall{{"recovery-shell", "exec_shell", command}}}
	next := waitTicker(t, ctx, requests)
	assert.Contains(t, shellFixtureToolResult(t, next, "recovery-shell"), `"stdout":"scoped Telegram restart"`)
	next.reply <- tickerTestResponse{text: "recovered answer"}
	waitShellFixtureAnswer(t, ctx, outputs, key.ThreadID, "recovered answer")
}

func TestRecoveryWorkerPreservesMarkerAcrossStopBeforeDispatch(t *testing.T) {
	for _, duringNotice := range []bool{false, true} {
		name := "before readiness"
		if duringNotice {
			name = "after claim during green notice"
		}
		t.Run(name, func(t *testing.T) {
			key := tickerTestKey
			original := conversation.RecoveryProgress{MessageID: "505", Text: "original progress"}
			state, _ := recoveryFixture(original)
			work, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			ctx := conversation.WithShutdownGrace(work, t.Context())
			ready := make(chan struct{})
			ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{state: state, ready: ready, authorized: func(context.Context) bool { return true }})
			green, orange := 0, 0
			opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				switch method {
				case "editMessageText":
					green++
					assert.Regexp(t, "^> original progress  \n> `[0-9:]{8}` "+restartProgressLine+"$", testProgressMarkdown(t, r.MultipartForm.Value))
					stop(conversation.ErrShutdown)
					// Simulate an edit without a platform acknowledgement. A
					// successful response can race with request cancellation.
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"message to edit not found"}`))
					return
				case "sendRichMessage":
					orange++
					assert.Equal(t, "🟠 已丢弃消息「queued」", progressTextWithoutTimestamps(t, testProgressText(t, r.MultipartForm.Value)))
				default:
					t.Errorf("unexpected Telegram method %s", method)
				}
				telegramOK(w, map[string]int{"message_id": 505})
			})
			b, err := bot.New(contextTestToken, opts...)
			require.NoError(t, err)
			queue := newTopicInbox()
			require.Empty(t, queue.discardStopped(incoming{restart: true}))
			if duringNotice {
				close(ready)
			} else {
				require.True(t, queue.enqueue(incoming{text: "queued"}))
				stop(conversation.ErrShutdown)
			}
			provider := modelFunc(func(context.Context, []conversation.Message) (string, error) {
				t.Error("recovery dispatched after stop")
				return "", conversation.ErrShutdown
			})
			serve(ctx, b, key, queue, provider, &summaryTurnHistory{}, zap.NewNop(), nil, nil)
			receipt, claimed, err := state.Claim(t.Context())
			require.NoError(t, err)
			require.True(t, claimed)
			if duringNotice {
				assert.Equal(t, 1, green)
				assert.Zero(t, orange)
				assert.Equal(t, original, receipt)
			} else {
				assert.Zero(t, green)
				assert.Equal(t, 1, orange)
				assert.Equal(t, "505", receipt.MessageID)
				assert.Equal(t, "🟠 已丢弃消息「queued」", progressTextWithoutTimestamps(t, receipt.Text))
			}
		})
	}
}
