package telegram

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestTelegramDoNothingInChat(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		for _, existingProgress := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/progress=%t", backend, existingProgress), func(t *testing.T) {
				lane := openTestLane(t, tickerTestKey)
				store := lane.History
				ctx, requests, provider := tickerTestModel(t, backend)
				queue, outputs, _ := startTickerTopic(t, ctx, provider, store, store)
				input := "Ordinary request"
				prefix := ""
				if existingProgress {
					input = "foreground request"
					prefix = "💭 working\n"
				}
				queue.enqueue(incoming{messageID: 1, text: input})
				req := waitTicker(t, ctx, requests)
				if !req.tools["do_nothing"] {
					t.Fatalf("ordinary chat tools = %v", req.tools)
				}
				if existingProgress {
					checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendRichMessage", "💭 working", "")
				}
				for i, args := range []string{`{}`, `{"reason":""}`, `{"reason":" \t\u2003"}`, `{"reason":42}`, `{"reason":null}`} {
					id := fmt.Sprintf("invalid-%d", i)
					req.reply <- tickerTestResponse{calls: []tickerTestCall{
						{id + "-sibling", "load_skill", `{"name":"fixture"}`},
						{id, "do_nothing", args},
					}}
					req = waitTicker(t, ctx, requests)
					if result := shellFixtureToolResult(t, req, id); !strings.Contains(result, `"error":`) {
						t.Fatalf("do_nothing(%s) = %s", args, result)
					}
					line := "❌ do_nothing `" + args + "`"
					prefix += line + "\n"
					if i == 0 && !existingProgress {
						checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendRichMessage", line, "")
					}
				}
				const args = `{"reason":"**Already done**\r\n<ready>\u2028No action"}`
				req.reply <- tickerTestResponse{calls: []tickerTestCall{
					{"before", "load_skill", `{"name":"fixture"}`},
					{"done", "do_nothing", args},
					{"after", "ask_question", `{"question":"Optional?","options":["A","B"],"mode":"single"}`},
				}}
				want := prefix + "💤 **Already done** <ready> No action"
				for {
					out := waitTicker(t, ctx, outputs)
					require.False(t, isRichReply(out), "silent turn must not send a final reply")
					got := progressTextWithoutTimestamps(t, testProgressText(t, out.form))
					if got == want {
						checkTickerDisplayText(t, out, "editMessageText", got, want, "101")
						break
					}
					require.True(t, strings.HasPrefix(prefix, got+"\n"), "unexpected intermediate display %q", got)
				}
				rows, err := lane.database.History(ctx, lane.scope, 0, 1<<63-1, 2)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "silent", rows[0].State)
				queue.enqueue(incoming{messageID: 2, text: "Next request"})
				req = waitTicker(t, ctx, requests)
				const skipped = `{"error":"skipped: do_nothing must run on its own"}`
				if req.items[0] != (tickerTestItem{kind: "user", text: input}) ||
					req.items[len(req.items)-1] != (tickerTestItem{kind: "user", text: "Next request"}) ||
					shellFixtureToolResult(t, req, "done") != `{"status":"handled"}` ||
					shellFixtureToolResult(t, req, "before") != skipped || shellFixtureToolResult(t, req, "after") != skipped {
					t.Fatalf("silent history replay = %+v", req.items)
				}
				for _, item := range req.items {
					require.NotEqual(t, "assistant", item.kind, "unexpected assistant reply in replay: %+v", item)
				}
				if req.callArgs["done"] != args {
					t.Fatalf("replayed reason = %s, want %s", req.callArgs["done"], args)
				}
				req.reply <- tickerTestResponse{text: "Next answer"}
				checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendRichMessage", "Next answer", "")
				_, turns := loadContextTestTurns(t, store, tickerTestKey)
				if len(turns) != 2 || turns[0].Assistant != "" || len(turns[0].ToolRounds) != 6 ||
					turns[0].ToolRounds[5].Calls[1].Arguments != args {
					t.Fatalf("silent turn archive = %+v", turns)
				}
			})
		}
	}
}

func TestTelegramDoNothingWithMultipleTimers(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			lane := openTestLane(t, tickerTestKey)
			store := lane.History
			seedTicker(t, store, tickerTestKey)
			other := conversation.TickerCommand{Action: "set", Name: "second", Interval: "5m", ExpiresIn: "1h", Description: "Check a second fixture"}
			if _, err := other.Execute(t.Context(), store, tickerTestKey, tickerTestStart); err != nil {
				t.Fatal(err)
			}
			ctx, requests, provider := tickerTestModel(t, backend)
			queue, outputs, tickers := startTickerTopic(t, ctx, provider, store, store)
			pollTestTicker(t, ctx, lane, tickers, tickerTestStart.Add(5*time.Minute))
			req := waitTicker(t, ctx, requests)
			require.Len(t, req.items, 1)
			require.Equal(t, "user", req.items[0].kind)
			live := req.items[0].text
			req.reply <- tickerTestResponse{calls: []tickerTestCall{{"list", "manage_ticker", `{"action":"list"}`}}}
			req = waitTicker(t, ctx, requests)
			require.Len(t, req.items, 3)
			require.Equal(t, live, req.items[0].text)
			require.Less(t, strings.Index(live, `"name":"report"`), strings.Index(live, `"name":"second"`))
			if !strings.Contains(live, `"name":"report"`) || !strings.Contains(live, `"name":"second"`) || !req.tools["manage_ticker"] {
				t.Fatalf("timer-only input = %q, tools = %v", live, req.tools)
			}
			req.reply <- tickerTestResponse{calls: []tickerTestCall{{"done", "do_nothing", `{"reason":"Both checked"}`}}}
			for {
				out := waitTicker(t, ctx, outputs)
				if !isProgressRich(out.form.Get("rich_message")) {
					t.Fatalf("unexpected timer reply: %+v", out)
				}
				text := progressTextWithoutTimestamps(t, testProgressText(t, out.form))
				if strings.Contains(text, "💤") {
					if strings.Count(text, "💤") != 1 || !strings.HasSuffix(text, "\n💤 Both checked") ||
						!strings.Contains(text, "定时器 report") || !strings.Contains(text, "定时器 second") {
						t.Fatalf("multi-timer progress = %q", text)
					}
					break
				}
			}
			// The silent progress line is emitted after both timer inputs have
			// been handled. The next message can now start its own turn.
			require.True(t, queue.enqueue(incoming{messageID: 1, text: "Next request"}))
			req = waitTicker(t, ctx, requests)
			require.Len(t, req.items, 6)
			require.Equal(t, live, liveTickerHistory(t, req.items[0].text))
			require.Equal(t, tickerTestItem{kind: "call", id: "list", text: "manage_ticker"}, req.items[1])
			require.Equal(t, "result", req.items[2].kind)
			require.Equal(t, "list", req.items[2].id)
			require.Equal(t, []tickerTestItem{
				{"call", "done", "do_nothing"},
				{"result", "done", `{"status":"handled"}`},
				{kind: "user", text: "Next request"},
			}, req.items[3:])
			req.reply <- tickerTestResponse{text: "Next answer"}
			checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendRichMessage", "Next answer", "")
			_, turns := loadContextTestTurns(t, store, tickerTestKey)
			checkTickerArchive(t, turns, []conversation.Turn{
				{User: live},
				{User: "Next request", Assistant: "Next answer"},
			})
		})
	}
}

func TestTelegramTickerCompletesDoNothingBeforeQueuedInput(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			lane := openTestLane(t, tickerTestKey)
			store := lane.History
			seedTicker(t, store, tickerTestKey)
			ctx, requests, provider := tickerTestModel(t, backend)
			queue, outputs, tickers := startTickerTopic(t, ctx, provider, store, store)
			pollTestTicker(t, ctx, lane, tickers, tickerTestStart.Add(5*time.Minute))
			first := waitTicker(t, ctx, requests)
			require.Len(t, first.items, 1)
			timerInput := first.items[0].text
			checkTickerEvents(t, timerInput, 5)
			checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendRichMessage", tickerTestTrigger, "")

			const followUp = "Add this to the current request."
			require.True(t, queue.enqueue(incoming{messageID: 102, text: followUp}))
			first.reply <- tickerTestResponse{calls: []tickerTestCall{
				{"handled", "do_nothing", `{"reason":"Timer handled"}`},
			}}
			second := waitTicker(t, ctx, requests)
			require.Len(t, second.items, 4)
			require.Equal(t, timerInput, liveTickerHistory(t, second.items[0].text))
			require.Equal(t, []tickerTestItem{{"call", "handled", "do_nothing"}, {"result", "handled", `{"status":"handled"}`}, {kind: "user", text: followUp}}, second.items[1:])
			second.reply <- tickerTestResponse{text: "Updated answer"}
			progress := tickerProgressBeforeReply(t, ctx, outputs, "Updated answer")
			require.Contains(t, progress, "💤 Timer handled")

			_, turns := loadContextTestTurns(t, store, tickerTestKey)
			checkTickerArchive(t, turns, []conversation.Turn{{
				User: timerInput,
			}, {User: followUp, Assistant: "Updated answer"}})
			require.Len(t, turns[0].ToolRounds, 1)
		})
	}
}
