package telegram

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func testOutboxOperation(ctx context.Context, attempt func(context.Context) (*models.Message, error)) *outboxOperation {
	return &outboxOperation{kind: outboxSendText, ctx: ctx, timeout: 2 * time.Second, attempt: attempt, done: make(chan outboxResult, 1)}
}

func TestTelegramOutboxFIFOAndChatIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		release := make(chan struct{})
		calls := make(chan string, 4)
		b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
			calls <- r.FormValue("chat_id") + "/" + r.FormValue("message_thread_id")
			if r.FormValue("message_thread_id") == "10" {
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			w := httptest.NewRecorder()
			telegramOK(w, models.Message{ID: 19})
			return w.Result(), nil
		})
		submit := func(chat int64, thread int) *outboxOperation {
			op := testOutboxOperation(t.Context(), func(ctx context.Context) (*models.Message, error) {
				return b.SendMessage(ctx, &bot.SendMessageParams{ChatID: chat, MessageThreadID: thread, Text: "fixture"})
			})
			require.NoError(t, o.enqueue(chat, op))
			return op
		}
		start := time.Now()
		first := submit(-1, 10)
		require.Equal(t, "-1/10", <-calls)
		second := submit(-1, 20)
		third := submit(-1, 11)
		other := submit(-2, 30)
		require.Equal(t, "-2/30", <-calls)
		require.NoError(t, (<-other.done).err)
		close(release)
		require.Equal(t, "-1/20", <-calls)
		require.Equal(t, "-1/11", <-calls)
		for _, op := range []*outboxOperation{first, second, third} {
			result := <-op.done
			require.NoError(t, result.err)
			require.Equal(t, 19, result.message.ID)
		}
		assert.Zero(t, time.Since(start))
	})
}

func TestTelegramOutboxFullAllowsOnlyProgressMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		o := newTelegramOutbox(t.Context(), zap.New(core))
		defer o.close()
		ctx := context.WithValue(t.Context(), outboxKey{}, o)
		release := make(chan struct{})
		inFlight := testOutboxOperation(ctx, func(ctx context.Context) (*models.Message, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, nil
		})
		require.NoError(t, o.enqueue(12345, inFlight))
		synctest.Wait()
		progress := func(id int) *outboxOperation {
			v, release := reserveProgressVersion(ctx, 12345)
			t.Cleanup(release)
			v.messageID = id
			op := testOutboxOperation(ctx, func(context.Context) (*models.Message, error) { return &models.Message{ID: id}, nil })
			op.kind, op.progress = outboxEditProgress, v
			return op
		}
		late, old := progress(70), progress(70)
		require.NoError(t, o.enqueue(12345, old))
		for range outboxCapacity - 1 {
			// A normal edit of the same ID is still a separate operation.
			require.NoError(t, o.enqueue(12345, testOutboxOperation(ctx, old.attempt)))
		}
		require.ErrorIs(t, o.enqueue(12345, progress(71)), errTelegramOutboxFull)
		newer := progress(70)
		require.NoError(t, o.enqueue(12345, newer))
		require.ErrorIs(t, (<-old.done).err, errTelegramSuperseded)
		require.ErrorIs(t, o.enqueue(12345, late), errTelegramSuperseded)
		o.mu.Lock()
		waiting := slices.Clone(o.chats[12345].waiting)
		o.mu.Unlock()
		require.Len(t, waiting, outboxCapacity)
		assert.Same(t, newer, waiting[0])
		require.Len(t, logs.All(), 1)
		assert.Equal(t, zap.ErrorLevel, logs.All()[0].Level)
		assert.Equal(t, map[string]any{"operation": "edit_progress", "capacity": int64(outboxCapacity)}, logs.All()[0].ContextMap())
		close(release)
		require.NoError(t, (<-newer.done).err)
	})
}

func TestTelegramOutboxRetryAndCooldown(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		transportErr  error
		want          []time.Duration
		wantNext      time.Duration
		wantExhausted bool
	}{
		{name: "retry after", status: 429, body: `{"ok":false,"error_code":429,"parameters":{"retry_after":25}}`, want: []time.Duration{0, 25 * time.Second, 50 * time.Second}, wantNext: 75 * time.Second, wantExhausted: true},
		{name: "fallback", status: 429, body: `{"ok":false,"error_code":429}`, want: []time.Duration{0, 500 * time.Millisecond}, wantNext: 500 * time.Millisecond},
		{name: "cooldown beyond deadline", status: 429, body: `{"ok":false,"error_code":429,"parameters":{"retry_after":65}}`, want: []time.Duration{0}, wantNext: 65 * time.Second, wantExhausted: true},
		{name: "exact deadline", status: 429, body: `{"ok":false,"error_code":429,"parameters":{"retry_after":60}}`, want: []time.Duration{0}, wantNext: 60 * time.Second, wantExhausted: true},
		{name: "inconsistent response", status: 502, body: `{"ok":false,"error_code":429}`, want: []time.Duration{0}},
		{name: "unconfirmed 429", status: 429, body: `{"error_code":429}`, want: []time.Duration{0}},
		{name: "contradictory 429", status: 429, body: `{"ok":true,"ok":false,"error_code":429}`, want: []time.Duration{0}},
		{name: "ambiguous acknowledgement", status: 500, body: `{"ok":true,"result":{"message_id":1}}`, want: []time.Duration{0}},
		{name: "bad request", status: 400, body: `{"ok":false,"error_code":400}`, want: []time.Duration{0}},
		{name: "ambiguous transport", transportErr: io.ErrUnexpectedEOF, want: []time.Duration{0}},
		{name: "attempt timeout", transportErr: context.DeadlineExceeded, want: []time.Duration{0}, wantNext: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := newTelegramOutbox(t.Context(), zap.NewNop())
				defer o.close()
				start := time.Now()
				var attempts []time.Duration
				var next time.Duration
				b := attachmentTestBot(t, func(_ string, r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					if r.FormValue("text") == "next" {
						next = time.Since(start)
						assert.Equal(t, 2*time.Second, time.Until(deadlineOf(r.Context())))
						telegramOK(w, models.Message{ID: 2})
						return w.Result(), nil
					}
					attempts = append(attempts, time.Since(start))
					if tc.transportErr == context.DeadlineExceeded {
						<-r.Context().Done()
					}
					if tc.transportErr != nil {
						return nil, tc.transportErr
					}
					if tc.name == "fallback" && len(attempts) == 2 {
						telegramOK(w, models.Message{ID: 1})
					} else {
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.body)
					}
					return w.Result(), nil
				})
				submit := func(text string) *outboxOperation {
					op := testOutboxOperation(t.Context(), func(ctx context.Context) (*models.Message, error) {
						return b.SendMessage(ctx, &bot.SendMessageParams{ChatID: 1, Text: text})
					})
					require.NoError(t, o.enqueue(1, op))
					return op
				}
				first, second := submit("first"), submit("next")
				result := <-first.done
				if tc.name == "fallback" {
					require.NoError(t, result.err)
					require.Equal(t, 1, result.message.ID)
				} else if tc.wantExhausted {
					require.ErrorIs(t, result.err, errTelegramRetryWindow)
					assert.NotErrorAs(t, result.err, new(*bot.TooManyRequestsError))
				} else {
					require.Error(t, result.err)
				}
				require.NoError(t, (<-second.done).err)
				assert.Equal(t, tc.want, attempts)
				assert.Equal(t, tc.wantNext, next)
			})
		})
	}
}

func deadlineOf(ctx context.Context) time.Time {
	deadline, _ := ctx.Deadline()
	return deadline
}

func TestTelegramOutboxIdleCooldownExpiresBeforeChatReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chatID = 1
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		start := time.Now()
		first := testOutboxOperation(t.Context(), func(context.Context) (*models.Message, error) {
			return nil, &bot.TooManyRequestsError{RetryAfter: 65}
		})
		require.NoError(t, o.enqueue(chatID, first))
		require.ErrorIs(t, (<-first.done).err, errTelegramRetryWindow)

		time.Sleep(64 * time.Second)
		o.mu.Lock()
		chat := o.chats[chatID]
		idle := chat != nil && chat.running && len(chat.waiting) == 0
		o.mu.Unlock()
		require.True(t, idle, "idle worker should retain the residual cooldown")

		time.Sleep(time.Second)
		synctest.Wait()
		o.mu.Lock()
		_, retained := o.chats[chatID]
		o.mu.Unlock()
		require.False(t, retained, "idle worker should retire at cooldown expiry")

		next := testOutboxOperation(t.Context(), func(context.Context) (*models.Message, error) {
			assert.Equal(t, 65*time.Second, time.Since(start))
			return &models.Message{ID: 1}, nil
		})
		require.NoError(t, o.enqueue(chatID, next))
		require.NoError(t, (<-next.done).err)
	})
}

func TestTelegramOutboxProgressDuringInFlightEdit(t *testing.T) {
	for _, limited := range []bool{false, true} {
		t.Run(fmt.Sprintf("429=%t", limited), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := newTelegramOutbox(t.Context(), zap.NewNop())
				defer o.close()
				ctx := context.WithValue(t.Context(), outboxKey{}, o)
				release := make(chan struct{})
				var calls []string
				edit := func(text string) *outboxOperation {
					op := testOutboxOperation(ctx, func(ctx context.Context) (*models.Message, error) {
						calls = append(calls, text)
						if text == "old" {
							select {
							case <-release:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
							if limited {
								return nil, &bot.TooManyRequestsError{RetryAfter: 1}
							}
						}
						return &models.Message{ID: 12}, nil
					})
					v, done := reserveProgressVersion(ctx, 1)
					t.Cleanup(done)
					v.messageID = 12
					op.kind, op.progress = outboxEditProgress, v
					require.NoError(t, o.enqueue(1, op))
					return op
				}
				old := edit("old")
				synctest.Wait()
				final := testOutboxOperation(ctx, func(context.Context) (*models.Message, error) {
					calls = append(calls, "final")
					return &models.Message{ID: 13}, nil
				})
				require.NoError(t, o.enqueue(1, final))
				middle := edit("middle")
				if limited {
					close(release)
					synctest.Wait() // The newer snapshot arrives during the retry cooldown.
				}
				latest := edit("latest")
				if !limited {
					close(release)
				}
				require.ErrorIs(t, (<-middle.done).err, errTelegramSuperseded)
				require.NoError(t, (<-latest.done).err)
				require.NoError(t, (<-final.done).err)
				if limited {
					assert.ErrorIs(t, (<-old.done).err, errTelegramSuperseded)
					assert.Equal(t, []string{"old", "latest", "final"}, calls)
				} else {
					require.NoError(t, (<-old.done).err)
					assert.Equal(t, []string{"old", "final", "latest"}, calls)
				}
			})
		})
	}
}

func TestTelegramOutboxDiscardsQueuedWorkOnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		first := testOutboxOperation(t.Context(), func(ctx context.Context) (*models.Message, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		called := false
		waiting := testOutboxOperation(t.Context(), func(context.Context) (*models.Message, error) {
			called = true
			return &models.Message{ID: 1}, nil
		})
		require.NoError(t, o.enqueue(1, first))
		require.NoError(t, o.enqueue(1, waiting))
		synctest.Wait()
		o.close()
		require.ErrorIs(t, (<-first.done).err, context.Canceled)
		assert.False(t, called)
		require.ErrorIs(t, (<-waiting.done).err, context.Canceled)
		fresh := newTelegramOutbox(t.Context(), zap.NewNop())
		defer fresh.close()
		assert.Empty(t, fresh.chats)
	})
}

func TestTelegramOutboxNewProgressKeepsFirstRetryDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		ctx := context.WithValue(t.Context(), outboxKey{}, o)
		start := time.Now()
		var times []time.Duration
		edit := func(delay int) *outboxOperation {
			op := testOutboxOperation(ctx, func(context.Context) (*models.Message, error) {
				times = append(times, time.Since(start))
				return nil, &bot.TooManyRequestsError{RetryAfter: delay}
			})
			version, release := reserveProgressVersion(ctx, 1)
			t.Cleanup(release)
			version.messageID = 12
			op.kind, op.progress = outboxEditProgress, version
			require.NoError(t, o.enqueue(1, op))
			return op
		}
		old := edit(40)
		synctest.Wait()
		next := testOutboxOperation(ctx, func(context.Context) (*models.Message, error) {
			times = append(times, time.Since(start))
			return &models.Message{ID: 13}, nil
		})
		require.NoError(t, o.enqueue(1, next))
		for range outboxCapacity - 1 {
			require.NoError(t, o.enqueue(1, testOutboxOperation(ctx, func(context.Context) (*models.Message, error) {
				return &models.Message{ID: 14}, nil
			})))
		}
		newer := edit(25)
		require.ErrorIs(t, (<-old.done).err, errTelegramSuperseded)
		require.ErrorIs(t, (<-newer.done).err, errTelegramRetryWindow)
		require.NoError(t, (<-next.done).err)
		assert.Equal(t, []time.Duration{0, 40 * time.Second, 65 * time.Second}, times)
	})
}

func TestTelegramOutboxLogsRetryAndWindowWithoutResponseDetails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		o := newTelegramOutbox(t.Context(), zap.New(core))
		defer o.close()
		start := time.Now()
		attempts := 0
		op := testOutboxOperation(t.Context(), func(ctx context.Context) (*models.Message, error) {
			attempts++
			if attempts == 1 {
				return nil, &bot.TooManyRequestsError{Message: "private response", RetryAfter: 59}
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		require.NoError(t, o.enqueue(12345, op))
		require.ErrorIs(t, (<-op.done).err, errTelegramRetryWindow)
		assert.Equal(t, time.Minute, time.Since(start))
		entries := logs.All()
		require.Len(t, entries, 2)
		assert.Equal(t, zap.WarnLevel, entries[0].Level)
		assert.Equal(t, "Telegram operation rate limited", entries[0].Message)
		assert.Equal(t, map[string]any{"operation": "send_text", "attempt": int64(1), "retry_delay": 59 * time.Second}, entries[0].ContextMap())
		assert.Equal(t, zap.ErrorLevel, entries[1].Level)
		assert.Equal(t, "Telegram retry window exhausted", entries[1].Message)
		assert.Equal(t, map[string]any{"operation": "send_text", "attempts": int64(2), "retry_window": time.Minute}, entries[1].ContextMap())
	})
}

func TestTelegramOutboxCanceledCallerLeavesChatCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), outboxKey{}, o))
		defer cancel()
		returned := make(chan error, 1)
		start := time.Now()
		go func() {
			_, err := queueTelegramMessage(ctx, 1, outboxSendText, time.Second, progressVersion{}, func(context.Context) (*models.Message, error) {
				return nil, &bot.TooManyRequestsError{RetryAfter: 7}
			})
			returned <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-returned, context.Canceled)
		assert.Zero(t, time.Since(start))
		next := testOutboxOperation(t.Context(), func(context.Context) (*models.Message, error) {
			return &models.Message{ID: 1}, nil
		})
		require.NoError(t, o.enqueue(1, next))
		require.NoError(t, (<-next.done).err)
		assert.Equal(t, 7*time.Second, time.Since(start))
	})
}

func TestAccessNoticeDispatcherDoesNotWaitForReceipts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		o := newTelegramOutbox(t.Context(), zap.New(core))
		defer o.close()
		release := make(chan struct{})
		requests := make(chan string, 3)
		b := attachmentTestBot(t, func(_ string, r *http.Request) (*http.Response, error) {
			chat := r.FormValue("chat_id")
			requests <- chat
			w := httptest.NewRecorder()
			if chat == "-1" {
				assert.Equal(t, "10", r.FormValue("message_thread_id"))
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				telegramOK(w, models.Message{ID: 19})
			} else {
				assert.Equal(t, "20", r.FormValue("message_thread_id"))
				assert.JSONEq(t, `{"message_id":22}`, r.FormValue("reply_parameters"))
				telegramOK(w, models.Message{}) // Missing delivery receipt.
			}
			return w.Result(), nil
		})
		notices := make(chan accessNotice, 1)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			runAccessNotices(t.Context(), b, notices, o)
		}()
		notices <- accessNotice{key: conversation.Key{ChatID: -1, ThreadID: 10}, userID: 99, messageID: 11}
		require.Equal(t, "-1", <-requests)
		notices <- accessNotice{key: conversation.Key{ChatID: -2, ThreadID: 20}, userID: 98, messageID: 22}
		require.Equal(t, "-2", <-requests)
		close(notices)
		<-stopped
		close(release)
		synctest.Wait()
		require.Empty(t, requests)
		entries := logs.All()
		require.Len(t, entries, 1)
		assert.Equal(t, "Telegram access notice delivery failed", entries[0].Message)
		assert.Equal(t, map[string]any{"operation": "access_notice", "attempts": int64(1), "outcome": "invalid_response"}, entries[0].ContextMap())
	})
}
