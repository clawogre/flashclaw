package telegram

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single/storetest"
	"flashclaw/internal/tools"
)

func TestTelegramWaitForFollowUpAndCommand(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, requests, provider := tickerTestModel(t, backend)
				ctx, cancel := context.WithCancel(ctx)
				batches := make(chan []models.Update, 1)
				outputs := make(chan contextTestOutput, 16)
				reactions := make(chan url.Values, 16)
				opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
					switch method {
					case "setMyCommands":
						telegramOK(w, true)
					case "setMessageReaction":
						reactions <- r.MultipartForm.Value
						telegramOK(w, true)
					case "getUpdates":
						select {
						case batch := <-batches:
							telegramOK(w, batch)
						case <-r.Context().Done():
							telegramOK(w, []models.Update{})
						}
					default:
						if method == "sendMessage" && strings.HasPrefix(r.FormValue("text"), "未授权。") {
							telegramOK(w, models.Message{ID: 801})
							return
						}
						contextTestReply(t, w, r, method, outputs)
					}
				})
				key := conversation.Key{ChatID: -40, ThreadID: 42}
				checkReactions := func(want ...int) {
					t.Helper()
					var ids []int
					for len(reactions) != 0 {
						form := <-reactions
						id, err := strconv.Atoi(form.Get("message_id"))
						assert.NoError(t, err)
						assert.Equal(t, strconv.FormatInt(key.ChatID, 10), form.Get("chat_id"))
						assert.JSONEq(t, `[{"type":"emoji","emoji":"⚡"}]`, form.Get("reaction"))
						ids = append(ids, id)
					}
					assert.Equal(t, want, ids)
				}
				const userID = 9
				workspace := t.TempDir()
				_, channels := storetest.Open(t, workspace)
				store := bindTestTopic(t, channels, userID, key).History
				done := make(chan error, 1)
				go func() {
					done <- RunScoped(ctx, contextTestToken, []int64{key.ChatID}, userID, provider, channels, zap.NewNop(), workspace, "", opts...)
				}()
				defer func() {
					cancel()
					assert.NoError(t, <-done)
				}()

				const original = "wait for a supplement"
				batches <- []models.Update{update(1, 1, key.ThreadID, key.ChatID, userID, original)}
				first := waitTicker(t, ctx, requests)
				checkReactions(1)
				startWaitFor(t, first, "follow", `{}`)
				checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendMessage", "⏳ 等待 1分", "")

				batches <- []models.Update{
					update(2, 2, key.ThreadID, key.ChatID, userID+1, "wrong user"),
					update(3, 3, key.ThreadID, key.ChatID+1, userID, "wrong chat"),
					commandUpdate(4, key.ThreadID, key.ChatID, userID+1, "/new"),
					update(5, 5, key.ThreadID+1, key.ChatID, userID, "another topic"),
				}
				other := waitTicker(t, ctx, requests)
				if !slices.Equal(other.items, []tickerTestItem{{kind: "user", text: "another topic"}}) {
					t.Fatalf("unrelated updates released the wait: %+v", other.items)
				}
				other.reply <- tickerTestResponse{text: "other reply"}
				out := waitTicker(t, ctx, outputs)
				if out.method != "sendRichMessage" || out.form.Get("message_thread_id") != strconv.Itoa(key.ThreadID+1) ||
					testRichMarkdown(t, out.form.Get("rich_message")) != "other reply" {
					t.Fatalf("unrelated topic reply = %+v", out)
				}
				synctest.Wait()
				checkReactions(5)
				if len(requests) != 0 {
					t.Fatal("unrelated updates started another model request in the waiting topic")
				}

				const supplement = "authorized supplement"
				u := update(6, 6, key.ThreadID, key.ChatID, userID, supplement)
				batches <- []models.Update{u, u}
				second := waitTicker(t, ctx, requests)
				checkReactions(6)
				want := []tickerTestItem{
					{kind: "user", text: original}, {"call", "follow", "wait_for"}, {"result", "follow", `{"reason":"follow_up"}`},
					{kind: "user", text: supplement},
				}
				if !slices.Equal(second.items, want) {
					t.Fatalf("follow-up continuation = %+v, want %+v", second.items, want)
				}
				_, rows := loadContextTestTurns(t, store, key)
				checkContextTestArchive(t, rows, []conversation.Turn{{User: original + "\n\n" + supplement}})
				startWaitFor(t, second, "reset", `{"seconds":3600}`)

				batches <- []models.Update{
					commandUpdate(7, key.ThreadID, key.ChatID, userID, "/new"),
					update(8, 8, key.ThreadID, key.ChatID, userID, "after reset"),
					update(9, 9, key.ThreadID, key.ChatID, userID, "second after reset"),
				}
				third := waitTicker(t, ctx, requests)
				want = append(want, tickerTestItem{"call", "reset", "wait_for"}, tickerTestItem{"result", "reset", `{"reason":"command"}`})
				if !slices.Equal(third.items, want) {
					t.Fatalf("command continuation = %+v, want %+v", third.items, want)
				}
				synctest.Wait() // Admit the whole batch before allowing the old turn to finish.
				checkReactions()
				third.reply <- tickerTestResponse{text: "old reply"}
				fourth := waitTicker(t, ctx, requests)
				checkReactions(8, 9)
				want = []tickerTestItem{{kind: "user", text: "after reset"}, {kind: "user", text: "second after reset"}}
				if !slices.Equal(fourth.items, want) {
					t.Fatalf("first request after reset = %+v, want %+v", fourth.items, want)
				}
				fourth.reply <- tickerTestResponse{text: "new reply"}
				var replies []string
				for len(replies) < 3 {
					out := waitTicker(t, ctx, outputs)
					switch {
					case out.method == "sendRichMessage":
						replies = append(replies, testRichMarkdown(t, out.form.Get("rich_message")))
					case out.form.Get("text") == "已开启新对话。":
						replies = append(replies, out.form.Get("text"))
					}
				}
				if !slices.Equal(replies, []string{"old reply", "已开启新对话。", "new reply"}) {
					t.Fatalf("reply order = %v", replies)
				}
				synctest.Wait()
				checkReactions()
				_, rows = loadContextTestTurns(t, store, key)
				checkContextTestArchive(t, rows, []conversation.Turn{
					{User: original + "\n\n" + supplement, Assistant: "old reply"},
					{User: "after reset\n\nsecond after reset", Assistant: "new reply"},
				})
			})
		})
	}
}

func TestTelegramWaitForTicker(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				database, channels := storetest.Open(t, t.TempDir())
				lane := bindTestLane(t, database, channels, tickerTestKey)
				store := lane.History
				other := conversation.Key{ChatID: tickerTestKey.ChatID, ThreadID: tickerTestKey.ThreadID + 1}
				otherLane := bindTestLane(t, database, channels, other)
				seedTicker(t, otherLane.History, other)
				gate := &waitForClaimGate{topicTickerStore: store, entered: make(chan struct{}), release: make(chan struct{})}
				ctx, requests, provider := tickerTestModel(t, backend)
				queue, outputs, tickers := startTickerTopic(t, ctx, provider, store, gate)
				const original = "wait for the due timer"
				queue.enqueue(incoming{messageID: 1, text: original})
				first := waitTicker(t, ctx, requests)
				gate.armed.Store(true)
				startWaitFor(t, first, "wait", `{"seconds":60}`)

				otherLane.fire(t, ctx, tickerTestStart.Add(5*time.Minute), 1, 1)
				tickers.signal() // A stale local signal while only the other topic has an event.
				synctest.Wait()
				select {
				case <-gate.entered:
					t.Fatal("a stale signal caused a claim before the wait ended")
				case got := <-requests:
					t.Fatalf("a stale signal ended the wait: %+v", got.items)
				default:
				}

				seedTicker(t, store, tickerTestKey)
				pollTestTicker(t, ctx, lane, tickers, tickerTestStart.Add(10*time.Minute))
				waitTicker(t, ctx, gate.entered)
				_, rows := loadContextTestTurns(t, store, tickerTestKey)
				checkContextTestArchive(t, rows, []conversation.Turn{{User: original}})
				if pending, err := store.HasPendingTickerEvents(ctx, tickerTestKey); err != nil || !pending {
					t.Fatalf("no durable event at the next checkpoint: %t, %v", pending, err)
				}
				if rounds := rows[0].ToolRounds; len(rounds) != 1 || len(rounds[0].Calls) != 1 ||
					rounds[0].Calls[0].HistoryResult() != `{"reason":"ticker"}` {
					t.Fatalf("wait result was not recorded before claiming events: %+v", rounds)
				}
				close(gate.release)

				second := waitTicker(t, ctx, requests)
				want := []tickerTestItem{{kind: "user", text: original}, {"call", "wait", "wait_for"}, {"result", "wait", `{"reason":"ticker"}`}}
				if len(second.items) != 4 || !slices.Equal(second.items[:3], want) || second.items[3].kind != "user" {
					t.Fatalf("timer continuation = %+v", second.items)
				}
				payload := second.items[3].text
				checkTickerEvents(t, payload, 5, 10)
				second.reply <- tickerTestResponse{text: "timer observed"}
				for {
					if out := waitTicker(t, ctx, outputs); out.method == "sendRichMessage" {
						checkTickerDisplay(t, out, "sendRichMessage", "timer observed", "")
						break
					}
				}
				synctest.Wait()
				if len(requests) != 0 {
					t.Fatal("the claimed event started another turn")
				}
				_, rows = loadContextTestTurns(t, store, tickerTestKey)
				checkTickerArchive(t, rows, []conversation.Turn{{User: original + "\n\n" + payload, Assistant: "timer observed"}})
				if pending, err := otherLane.History.HasPendingTickerEvents(ctx, other); err != nil || !pending {
					t.Fatalf("other topic lost its events: %t, %v", pending, err)
				}
			})
		})
	}
}

type waitForClaimGate struct {
	topicTickerStore
	armed            atomic.Bool
	entered, release chan struct{}
}

func (s *waitForClaimGate) ClaimTickerInputs(ctx context.Context, key conversation.Key, turnID int64, limit int, claimed func(int64, []conversation.TickerEvent)) (string, error) {
	if s.armed.CompareAndSwap(true, false) {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return s.topicTickerStore.ClaimTickerInputs(ctx, key, turnID, limit, claimed)
}

func startWaitFor(t *testing.T, req tickerTestRequest, id, args string) {
	t.Helper()
	if !req.tools["wait_for"] {
		t.Fatal("Telegram request did not advertise wait_for")
	}
	req.reply <- tickerTestResponse{calls: []tickerTestCall{{id, "wait_for", args}}}
	synctest.Wait()
}

func TestTelegramWaitForPrequeuedInput(t *testing.T) {
	t.Run("text held at timer handoff", func(t *testing.T) {
		queue := newTopicInbox()
		queue.pending = incoming{text: "held for the worker"}
		queue.enqueue(incoming{text: "arrived afterward"})
		if got := queue.waitInput(true, nil); got != tools.WaitFollowUp {
			t.Fatalf("wait reason for held text = %q", got)
		}
		if got := drainFollowUpTexts(queue.drainFollowUps(maxFollowUps, nil)); !slices.Equal(got, []string{"held for the worker", "arrived afterward"}) {
			t.Fatalf("checkpoint reordered held input: %v", got)
		}
	})
	t.Run("album at the head", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			queue := newTopicInbox()
			album := &photoAlbum{group: "fixture", members: []incoming{{messageID: 1}}}
			queue.enqueue(incoming{album: album})
			ctx := bindWaitForTest(t.Context(), queue)
			turn := tools.ForTurn(ctx, nil)
			result := make(chan tools.TurnResult, 1)
			go func() { result <- turn.Execute(ctx, "wait_for", `{"seconds":1}`) }()
			synctest.Wait()
			text := incoming{text: "after the album"}
			queue.enqueue(text)
			synctest.Wait()
			if len(result) != 0 {
				t.Fatal("text behind the album woke the wait")
			}
			if got := <-result; got.Output != `{"reason":"timeout"}` {
				t.Fatalf("wait with an album barrier = %+v", got)
			}
			if got := queue.drainFollowUps(maxFollowUps, nil); len(got) != 0 {
				t.Fatalf("checkpoint passed the album: %+v", got)
			}
			if got := queue.next(); got.album != album || got.messageID != 1 || queue.next() != text {
				t.Fatalf("album or later text was lost: %+v", got)
			}
		})
	})
	t.Run("eligible follow-ups", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			queue := newTopicInbox()
			queue.enqueue(incoming{text: "first"})
			queue.enqueue(incoming{text: "second"})
			<-queue.arrived // The queue itself suffices even after a notification was read.
			ctx := bindWaitForTest(t.Context(), queue)
			start := time.Now()
			if got := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", `{}`); got.Output != `{"reason":"follow_up"}` || time.Since(start) != 0 {
				t.Fatalf("wait with queued input = %+v after %s", got, time.Since(start))
			}
			if got := drainFollowUpTexts(queue.drainFollowUps(maxFollowUps, nil)); !slices.Equal(got, []string{"first", "second"}) || queue.next() != (incoming{}) {
				t.Fatalf("checkpoint after the wait = %v", got)
			}
		})
	})
	t.Run("command behind an attachment", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			queue := newTopicInbox()
			attachment := incoming{attachment: &attachment{kind: "photo"}}
			text := incoming{text: "after the attachment"}
			command := incoming{command: commandNew}
			queue.enqueue(attachment)
			queue.enqueue(text)
			ctx := bindWaitForTest(t.Context(), queue)
			turn := tools.ForTurn(ctx, nil)
			if got := turn.Execute(ctx, "wait_for", `{"seconds":1}`); got.Output != `{"reason":"timeout"}` {
				t.Fatalf("ineligible input released the wait: %+v", got)
			}
			queue.enqueue(command)
			if got := turn.Execute(ctx, "wait_for", `{}`); got.Output != `{"reason":"command"}` {
				t.Fatalf("queued command did not release the wait: %+v", got)
			}
			for _, want := range []incoming{attachment, text, command} {
				if got := queue.next(); got != want {
					t.Fatalf("queue item = %+v, want %+v", got, want)
				}
			}
		})
	})
}

func TestTelegramWaitForLongDuration(t *testing.T) {
	for _, tc := range []struct {
		name, args, want string
		elapsed          time.Duration
	}{
		{"default timeout", `{}`, `{"reason":"timeout"}`, time.Minute},
		{"maximum timeout", `{"seconds":3600}`, `{"reason":"timeout"}`, time.Hour},
		{"above maximum", `{"seconds":3601}`, `{"error":"seconds must be an integer from 1 to 3600"}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := bindWaitForTest(t.Context(), newTopicInbox())
				start := time.Now()
				got := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", tc.args)
				assert.JSONEq(t, tc.want, got.Output)
				assert.Equal(t, tc.elapsed, time.Since(start))
			})
		})
	}
}

func TestTelegramWaitForLongFollowUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := newTopicInbox()
		ctx := bindWaitForTest(t.Context(), queue)
		turn := tools.ForTurn(ctx, nil)
		result := make(chan tools.TurnResult, 1)
		go func() { result <- turn.Execute(ctx, "wait_for", `{"seconds":3600}`) }()
		synctest.Wait()
		start := time.Now()
		time.Sleep(2 * time.Minute)
		queue.enqueue(incoming{text: "follow-up after two minutes"})
		assert.JSONEq(t, `{"reason":"follow_up"}`, (<-result).Output)
		assert.Equal(t, 2*time.Minute, time.Since(start))
	})
}

func TestTelegramWaitForCancellation(t *testing.T) {
	for _, source := range []string{"turn", "caller"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				turnCtx, cancelTurn := context.WithCancel(t.Context())
				defer cancelTurn()
				callerCtx, cancelCall := context.WithCancel(t.Context())
				defer cancelCall()
				turn := tools.ForTurn(bindWaitForTest(turnCtx, newTopicInbox()), nil)
				result := make(chan tools.TurnResult, 1)
				go func() { result <- turn.Execute(callerCtx, "wait_for", `{"seconds":60}`) }()
				synctest.Wait()
				if len(result) != 0 {
					t.Fatal("wait exited before cancellation")
				}
				start := time.Now()
				if source == "turn" {
					cancelTurn()
				} else {
					cancelCall()
				}
				got := <-result
				if got.Output != `{"error":"tool call canceled"}` || got.Terminal != nil || time.Since(start) != 0 {
					t.Fatalf("canceled wait = %+v after %s", got, time.Since(start))
				}
			})
		})
	}
}

func bindWaitForTest(ctx context.Context, queue *topicInbox) context.Context {
	return tools.WithTelegramWait(ctx, func(ctx context.Context) tools.WaitReason {
		return queue.waitFor(ctx, nil, true, nil, zap.NewNop())
	})
}
