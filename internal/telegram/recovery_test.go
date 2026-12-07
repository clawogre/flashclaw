package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
)

func TestRecoveryMarkerProgressNormalization(t *testing.T) {
	// The supplementary character contributes two UTF-16 code units.
	exact := strings.Repeat("a", turnProgressMaxUTF16-2) + "😀"
	for _, tc := range []struct {
		name     string
		progress acknowledgedProgress
		want     acknowledgedProgress
	}{
		{name: "zero message ID", progress: acknowledgedProgress{Text: "progress"}},
		{name: "negative message ID", progress: acknowledgedProgress{MessageID: -1, Text: "progress"}},
		{name: "over limit", progress: acknowledgedProgress{MessageID: 5, Text: exact + "a"}},
		{name: "empty text", progress: acknowledgedProgress{MessageID: 5}, want: acknowledgedProgress{MessageID: 5}},
		{name: "exact limit", progress: acknowledgedProgress{MessageID: 5, Text: exact}, want: acknowledgedProgress{MessageID: 5, Text: exact}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := conversation.Key{ChatID: -9, ThreadID: 4}
			t.Run("save", func(t *testing.T) {
				store := recoveryFiles{directory: filepath.Join(t.TempDir(), "recovery"), userID: 7}
				require.NoError(t, store.save(key, tc.progress))

				data, err := os.ReadFile(store.name(key))
				require.NoError(t, err)
				var stored acknowledgedProgress
				require.NoError(t, json.Unmarshal(data, &stored))
				assert.Equal(t, tc.want, stored)
			})
			t.Run("list authorized", func(t *testing.T) {
				store := recoveryFiles{directory: filepath.Join(t.TempDir(), "recovery"), userID: 7}
				require.NoError(t, os.Mkdir(store.directory, 0700))
				data, err := json.Marshal(tc.progress)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(store.name(key), data, 0600))

				markers, err := store.listAuthorized(map[int64]bool{key.ChatID: true})
				require.NoError(t, err)
				assert.Equal(t, []recoveryMarker{{key: key, progress: tc.want}}, markers)
			})
		})
	}
}

func TestRecoveryMarkerAuthorizationAndClaim(t *testing.T) {
	store := recoveryFiles{directory: filepath.Join(t.TempDir(), "recovery"), userID: 7}
	allowed := conversation.Key{ChatID: -9, ThreadID: 4}
	denied := conversation.Key{ChatID: -10, ThreadID: 4}
	otherUser := store
	otherUser.userID++
	progress := acknowledgedProgress{MessageID: 505, Text: "fixture progress"}
	require.NoError(t, store.save(allowed, progress))
	require.NoError(t, store.save(denied, acknowledgedProgress{}))
	require.NoError(t, otherUser.save(allowed, acknowledgedProgress{}))
	markers, err := store.listAuthorized(map[int64]bool{allowed.ChatID: true})
	require.NoError(t, err)
	require.Equal(t, []recoveryMarker{{key: allowed, progress: progress}}, markers)

	marker := markers[0]
	notices, turns := 0, 0
	send := func(_ context.Context, key conversation.Key, id int, text string) error {
		notices++
		assert.Equal(t, allowed, key)
		assert.Equal(t, 505, id)
		assert.Equal(t, "fixture progress\n"+restartProgressLine, text)
		return nil
	}
	turn := func(context.Context) error {
		turns++
		return nil
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, marker.resume(stopped, store.claim, send, turn), context.Canceled)
	markers, err = store.listAuthorized(map[int64]bool{allowed.ChatID: true})
	require.NoError(t, err)
	require.Len(t, markers, 1)
	require.NoError(t, marker.resume(t.Context(), store.claim, send, turn))
	require.NoError(t, marker.resume(t.Context(), store.claim, send, turn))
	assert.Equal(t, 1, notices)
	assert.Equal(t, 1, turns)
}

func TestRecoveryNoticeDoesNotRetryUncertainEdit(t *testing.T) {
	uncertain := errors.New("synthetic uncertain edit")
	marker := recoveryMarker{progress: acknowledgedProgress{MessageID: 3, Text: "progress"}}
	var ids []int
	err := marker.announce(t.Context(), func(_ context.Context, _ conversation.Key, id int, _ string) error {
		ids = append(ids, id)
		return uncertain
	})
	require.ErrorIs(t, err, uncertain)
	assert.Equal(t, []int{3}, ids)
}

func TestRecoveryWorkerWaitsForSupplementAndKeepsCommandQueued(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				key := tickerTestKey
				store := openTestTopic(t, key).History
				id, err := store.BeginTurn(t.Context(), key, conversation.RestartEvent)
				require.NoError(t, err)
				require.NoError(t, store.FinishTurn(t.Context(), key, id, "prior answer"))
				ctx, requests, provider := tickerTestModel(t, backend)
				ctx, cancel := context.WithCancel(ctx)
				files := recoveryFiles{directory: filepath.Join(t.TempDir(), "recovery"), userID: 9}
				marker := recoveryMarker{key: key, progress: acknowledgedProgress{MessageID: 505, Text: "earlier progress"}}
				require.NoError(t, files.save(key, marker.progress))
				ready := make(chan struct{})
				ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{marker: marker, store: files, ready: ready})
				outputs := make(chan contextTestOutput, 12)
				edits := make(chan string, 1)
				opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
					if method == "editMessageText" && r.FormValue("message_id") == "505" {
						edits <- r.FormValue("text")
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
				assert.Equal(t, "earlier progress\n"+restartProgressLine, waitTicker(t, ctx, edits))
				green := waitTicker(t, ctx, outputs)
				assert.Equal(t, "sendMessage", green.method)
				assert.Equal(t, restartProgressLine, green.form.Get("text"))
				assert.Equal(t, strconv.Itoa(key.ThreadID), green.form.Get("message_thread_id"))

				first := waitTicker(t, ctx, requests)
				restartRole := "system"
				if backend == "codex" {
					restartRole = "developer"
				}
				want := []tickerTestItem{
					{kind: "user", text: conversation.RestartEvent},
					{kind: "assistant", text: "prior answer"},
					{kind: restartRole, text: conversation.RestartEvent},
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
				third.reply <- tickerTestResponse{text: "recovered answer"}

				var delivered []string
				for len(delivered) < 2 {
					out := waitTicker(t, ctx, outputs)
					switch {
					case out.method == "sendRichMessage":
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

func TestRecoveryWorkerPreservesMarkerAcrossStopBeforeDispatch(t *testing.T) {
	for _, duringNotice := range []bool{false, true} {
		name := "before readiness"
		if duringNotice {
			name = "after claim during green notice"
		}
		t.Run(name, func(t *testing.T) {
			key := tickerTestKey
			files := recoveryFiles{directory: filepath.Join(t.TempDir(), "recovery"), userID: 9}
			marker := recoveryMarker{key: key, progress: acknowledgedProgress{MessageID: 505, Text: "original progress"}}
			require.NoError(t, files.save(key, marker.progress))
			work, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			ctx := conversation.WithShutdownGrace(work, t.Context())
			ready := make(chan struct{})
			ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{marker: marker, store: files, ready: ready})
			green, orange := 0, 0
			opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				switch method {
				case "editMessageText":
					green++
					assert.Equal(t, "original progress\n"+restartProgressLine, r.FormValue("text"))
					stop(conversation.ErrShutdown)
				case "sendMessage":
					orange++
					assert.Equal(t, "🟠 已丢弃消息「queued」", r.FormValue("text"))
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
			markers, err := files.listAuthorized(map[int64]bool{key.ChatID: true})
			require.NoError(t, err)
			require.Len(t, markers, 1)
			if duringNotice {
				assert.Equal(t, 1, green)
				assert.Zero(t, orange)
				assert.Equal(t, acknowledgedProgress{}, markers[0].progress)
			} else {
				assert.Zero(t, green)
				assert.Equal(t, 1, orange)
				assert.Equal(t, marker, markers[0])
			}
		})
	}
}
