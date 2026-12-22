package telegram

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
)

func TestTelegramTickerAdmitsText(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		for _, toolName := range []string{"manage_ticker", "wait_for"} {
			t.Run(backend+"/"+toolName, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					lane := openTestLane(t, tickerTestKey)
					store := lane.History
					ctx, requests, provider := tickerTestModel(t, backend)
					key := tickerTestKey
					gate := &tickerListGate{topicTickerStore: store, entered: make(chan struct{}), release: make(chan struct{})}
					ctx, cancel := context.WithCancel(withTopicTickers(ctx, gate, key, func() time.Time { return tickerTestStart }))
					defer cancel()
					outputs := make(chan contextTestOutput, 16)
					reactions := make(chan url.Values, 8)
					b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
						if method == "setMessageReaction" {
							reactions <- r.MultipartForm.Value
						}
						contextTestReply(t, w, r, method, outputs)
					})...)
					require.NoError(t, err)
					queue := newTopicInbox()
					seedTicker(t, store, key)
					tickers := tickersIn(ctx)
					pollTestTicker(t, ctx, lane, tickers, tickerTestStart.Add(5*time.Minute))
					timerItem, ok := nextTopicItem(ctx, queue, false, false, zap.NewNop())
					require.True(t, ok)
					require.NotNil(t, timerItem.ticker)
					done := make(chan struct{})
					go func() {
						defer close(done)
						serveTurn(ctx, b, key, conversation.New(provider, store, key), queue, timerItem, zap.NewNop(), nil, nil)
					}()
					defer func() { cancel(); <-done }()

					first := waitTicker(t, ctx, requests)
					require.Len(t, first.items, 1)
					original := first.items[0].text
					checkTickerEvents(t, original, 5)
					require.Equal(t, []tickerTestItem{{kind: "user", text: original}}, first.items)
					require.Empty(t, reactions)
					wantResult := `{"reason":"follow_up"}`
					if toolName == "wait_for" {
						require.True(t, first.tools["manage_ticker"])
						startWaitFor(t, first, "tool", `{"seconds":60}`)
					} else {
						first.reply <- tickerTestResponse{calls: []tickerTestCall{{"tool", toolName, `{"action":"list"}`}}}
						waitTicker(t, ctx, gate.entered)
					}

					const supplement = "补充原文\n\tSecond line."
					quote := conversation.TickerInput(nil)
					msg := update(20, 20, key.ThreadID, key.ChatID, 710, supplement).Message
					msg.Quote = &models.TextQuote{Text: quote}
					routed, item, ok := route(msg, key.ChatID, 710, 100, "", nil)
					require.True(t, ok)
					require.Equal(t, key, routed)
					start := time.Now()
					require.True(t, queue.enqueue(item))
					if toolName != "wait_for" {
						synctest.Wait()
						require.Empty(t, requests, "follow-up interrupted the running tool")
						select {
						case <-done:
							t.Fatal("timer turn ended while the tool was blocked")
						default:
						}
						require.Empty(t, reactions, "follow-up was acknowledged before admission")
						close(gate.release)
					}

					second := waitTicker(t, ctx, requests)
					require.Zero(t, time.Since(start), "queued text should resume without waiting for a timeout")
					require.Len(t, second.items, 4)
					require.Equal(t, []tickerTestItem{{kind: "user", text: original}, {"call", "tool", toolName}}, second.items[:2])
					require.Equal(t, "result", second.items[2].kind)
					require.Equal(t, "tool", second.items[2].id)
					if toolName == "manage_ticker" {
						require.Contains(t, second.items[2].text, `"name":"report"`)
						wantResult = second.items[2].text
					}
					require.Equal(t, wantResult, second.items[2].text)
					require.Equal(t, first.toolWire, second.toolWire)
					require.Equal(t, "user", second.items[3].kind)
					checkTextReply(t, second.items[3].text, supplement, &quote)
					reaction := waitTicker(t, ctx, reactions)
					require.Equal(t, strconv.Itoa(msg.ID), reaction.Get("message_id"))
					require.Equal(t, strconv.FormatInt(key.ChatID, 10), reaction.Get("chat_id"))
					require.JSONEq(t, `[{"type":"emoji","emoji":"⚡"}]`, reaction.Get("reaction"))
					// The timer turn's final checkpoint must leave the queue behind
					// the first ineligible item for the normal worker handoff.
					media := incoming{messageID: 21, attachment: &attachment{kind: "document"}}
					command := incoming{messageID: 22, command: commandCompact}
					later := incoming{messageID: 23, text: "After the command"}
					for _, queued := range []incoming{media, command, later} {
						require.True(t, queue.enqueue(queued))
					}
					second.reply <- tickerTestResponse{text: "Timer answer"}
					var progress int
					out := waitTicker(t, ctx, outputs)
					for ; !isRichReply(out); out = waitTicker(t, ctx, outputs) {
						if strings.Contains(testProgressText(t, out.form), "↪️ 已接入补充") && out.method == "sendRichMessage" {
							require.Equal(t, strconv.Itoa(key.ThreadID), out.form.Get("message_thread_id"))
							progress++
						}
					}
					checkTickerDisplay(t, out, "sendRichMessage", "Timer answer", "")
					<-done
					require.Equal(t, 1, progress)
					require.Empty(t, reactions)
					for _, queued := range []incoming{media, command, later} {
						require.Equal(t, queued, queue.next())
					}
					_, rows := loadContextTestTurns(t, store, key)
					checkTickerArchive(t, rows, []conversation.Turn{{
						User: original + "\n\n" + second.items[3].text, Assistant: "Timer answer",
					}})
					require.Len(t, rows[0].ToolRounds, 1)
					require.Len(t, rows[0].ToolRounds[0].Calls, 1)
					require.Equal(t, wantResult, rows[0].ToolRounds[0].Calls[0].HistoryResult())
				})
			})
		}
	}
}
