package telegram

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestTelegramDoNothingInChat(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		for _, existingProgress := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/progress=%t", backend, existingProgress), func(t *testing.T) {
				store := openContextTestStore(t)
				finalized := make(chan int64, 2)
				require.NoError(t, store.EnableEpochs(t.Context(), func(id int64) { finalized <- id }))
				ctx, requests, provider := tickerTestModel(t, backend)
				queue, outputs, _ := startTickerTopic(t, ctx, provider, store, store)
				input := "Ordinary request"
				method, messageID, prefix := "sendMessage", "", ""
				if existingProgress {
					input = "foreground request"
					method, messageID, prefix = "editMessageText", "101", "🧠 working\n"
				}
				queue.enqueue(incoming{messageID: 1, text: input})
				req := waitTicker(t, ctx, requests)
				if !req.tools["do_nothing"] {
					t.Fatalf("ordinary chat tools = %v", req.tools)
				}
				if existingProgress {
					checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendMessage", "🧠 working", "")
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
					select {
					case out := <-outputs:
						t.Fatalf("invalid call produced progress or a final reply: %+v", out)
					default:
					}
				}
				const args = `{"reason":"**Already done**\r\n<ready>\u2028No action"}`
				req.reply <- tickerTestResponse{calls: []tickerTestCall{
					{"before", "load_skill", `{"name":"fixture"}`},
					{"done", "do_nothing", args},
					{"after", "ask_question", `{"question":"Optional?","options":["A","B"],"mode":"single"}`},
				}}
				checkTickerProgress(t, waitTicker(t, ctx, outputs), method, prefix+"💤 **Already done** <ready> No action", messageID)
				epochID := waitTicker(t, ctx, finalized)
				epoch, err := store.Epoch(ctx, epochID)
				if err != nil || epoch.CurrentVersion != 1 {
					t.Fatalf("silent turn epoch = %+v, %v", epoch, err)
				}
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
			store := openContextTestStore(t)
			seedTicker(t, store, tickerTestKey)
			other := conversation.TickerCommand{Action: "set", Name: "second", Interval: "5m", ExpiresIn: "1h", Description: "Check a second fixture"}
			if _, err := other.Execute(t.Context(), store, tickerTestKey, tickerTestStart); err != nil {
				t.Fatal(err)
			}
			ctx, requests, provider := tickerTestModel(t, backend)
			queue, outputs, tickers := startTickerTopic(t, ctx, provider, store, store)
			pollTestTicker(t, ctx, tickers, tickerTestStart.Add(5*time.Minute))
			req := waitTicker(t, ctx, requests)
			var live string
			for _, item := range req.items {
				if item.kind == "user" {
					live += item.text
				}
			}
			if !strings.Contains(live, `"name":"report"`) || !strings.Contains(live, `"name":"second"`) || req.tools["manage_ticker"] {
				t.Fatalf("timer-only input = %q, tools = %v", live, req.tools)
			}
			queue.enqueue(incoming{messageID: 1, text: "Next request"})
			req.reply <- tickerTestResponse{calls: []tickerTestCall{{"done", "do_nothing", `{"reason":"Both checked"}`}}}
			for {
				out := waitTicker(t, ctx, outputs)
				if out.method != "sendMessage" && out.method != "editMessageText" {
					t.Fatalf("unexpected timer reply: %+v", out)
				}
				text := progressTextWithoutTimestamps(t, out.form.Get("text"))
				if strings.Contains(text, "💤") {
					if strings.Count(text, "💤") != 1 || !strings.HasSuffix(text, "\n💤 Both checked") ||
						!strings.Contains(text, "定时器 report") || !strings.Contains(text, "定时器 second") {
						t.Fatalf("multi-timer progress = %q", text)
					}
					break
				}
			}
			req = waitTicker(t, ctx, requests)
			if req.items[len(req.items)-1].text != "Next request" || shellFixtureToolResult(t, req, "done") != `{"status":"handled"}` {
				t.Fatalf("turn after multiple timers = %+v", req.items)
			}
			req.reply <- tickerTestResponse{text: "Next answer"}
			checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendRichMessage", "Next answer", "")
		})
	}
}
