package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

func TestServeFinalAttachmentEventCheckpoints(t *testing.T) {
	const prose = "Here is the requested report."
	const input = "Please send the report as a file."
	const shellCompletion = "🏁 任务结束：「未命名任务」"
	marker := testAttachmentMarker("document", "media/outbound/report.txt", "")
	for _, backend := range []string{"openai", "codex"} {
		for _, tc := range []struct {
			name, event, when string
			only, silent      bool
		}{
			{name: "dry checkpoints"},
			{name: "timer first", event: "timer", when: "first"},
			{name: "timer later", event: "timer", when: "later"},
			{name: "completion first", event: "shell", when: "first"},
			{name: "completion later", event: "shell", when: "later"},
			{name: "completion only", event: "shell", when: "first", only: true},
			{name: "silent completion", event: "shell", when: "first", only: true, silent: true},
			{name: "silent timer", event: "timer", when: "first", only: true, silent: true},
			{name: "superseded reply"},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				ctx, requests, model := tickerTestModel(t, backend)
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				scope := conversation.ShellJobScope{Key: tickerTestKey}
				key := scope.Key
				lane := openTestLane(t, key)
				store := lane.History
				var jobs sqlite.ChannelJobs
				jobs.Bind(lane.ChannelSession)
				media := attachmentTestWorkspace(t, map[string]string{"report.txt": "local report"})
				logger := zap.NewNop()
				ctx = withTopicTickers(ctx, store, key, func() time.Time { return tickerTestStart })
				ctx = withTopicShellCompletions(ctx, store, key)
				shells := tools.NewScopedBackgroundShells(ctx, &jobs, []int64{key.ChatID}, false, media.workspace, logger, nil)
				defer shells.Close()
				ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)

				// Record a fixture event in SQLite without running any shell command.
				exit := shellEvent(strings.Repeat("A", 26), 0)
				addEvent := func() {
					switch tc.event {
					case "timer":
						seedTicker(t, store, key)
						lane.fire(t, ctx, tickerTestStart.Add(5*time.Minute), 1, 1)
						tickersIn(ctx).signal()
					case "shell":
						ok, err := jobs.CreateShellJob(ctx, scope, exit.ID, "")
						if !ok || err != nil {
							t.Fatalf("seed shell job = %t, %v", ok, err)
						}
						ok, err = jobs.RecordShellExit(ctx, scope, conversation.ShellJob{ID: exit.ID, State: exit.State, ExitCode: &exit.ExitCode})
						if !ok || err != nil {
							t.Fatalf("seed completion = %t, %v", ok, err)
						}
					}
				}
				if tc.when == "first" {
					addEvent()
				}
				message := update(1, 17, key.ThreadID, key.ChatID, 710, input).Message
				_, item, ok := route(message, key.ChatID, 710, 100, "", nil)
				if !ok || !item.directText {
					t.Fatal("direct fixture did not route")
				}
				if tc.only {
					var ok bool
					item, ok = nextTopicItem(ctx, newTopicInbox(), false, tc.event == "shell", logger)
					if !ok || (item.completion == nil && item.ticker == nil) {
						t.Fatal("live fixture event did not route")
					}
				}
				var deliveries []string
				var sawShellCompletion bool
				b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch method {
					case "sendChatAction", "setMessageReaction":
						telegramOK(w, true)
						return w.Result(), nil
					case "sendDocument":
						if got := testMultipartFile(t, r, "document"); got.content != "local report" {
							t.Errorf("unexpected document: %+v", got)
						}
						deliveries = append(deliveries, "file")
					case "sendMessage", "sendRichMessage", "editMessageText":
						text := testDisplayText(t, r.MultipartForm.Value)
						if method == "sendRichMessage" && !isProgressRich(r.FormValue("rich_message")) {
							if text != prose || len(r.MultipartForm.File) != 0 {
								t.Errorf("unexpected final reply: %v", r.Form)
							}
							deliveries = append(deliveries, "text")
						} else if text == attachmentContextNotice {
							deliveries = append(deliveries, "notice")
						} else {
							completed := false
							if strings.Contains(text, shellCompletion) {
								lines := strings.Split(progressTextWithoutTimestamps(t, text), "\n")
								completionCount := 0
								for _, line := range lines {
									if line == shellCompletion {
										completionCount++
									}
								}
								if completionCount != 1 || tc.event != "shell" {
									t.Errorf("unexpected shell completion progress: %q", text)
								}
								completed = completionCount == 1
								sawShellCompletion = sawShellCompletion || completed
							}
							if len(r.MultipartForm.File) != 0 || (!completed && !strings.Contains(text, "定时器 report") &&
								!strings.Contains(text, "已接入补充") && !strings.Contains(text, "加载技能 fixture") && !strings.Contains(text, "💤 Fixture handled")) {
								t.Errorf("unexpected text or attachment: %q", text)
							}
						}
					default:
						t.Errorf("unexpected API method %s", method)
					}
					if method != "editMessageText" {
						checkAttachmentTopic(t, method, r, key)
					}
					telegramOK(w, models.Message{ID: 50})
					return w.Result(), nil
				})
				queue := newTopicInbox()
				session := conversation.New(model, store, key)
				done := make(chan struct{})
				go func() {
					defer close(done)
					if item.completion != nil {
						serveShellCompletion(ctx, b, session, queue, item.completion, nil, logger, media)
					} else {
						serveTurn(ctx, b, key, session, queue, item, logger, media, nil)
					}
				}()
				defer func() { cancel(); <-done }()

				checkRequest := func(req tickerTestRequest, event string) {
					t.Helper()
					if req.tools["send_telegram_media"] {
						t.Error("advertised the removed Telegram upload tool")
					}
					if !tc.only && (!req.tools["exec_shell"] || !req.tools["query_shell"] || !req.tools["wait_for"] || !req.tools["manage_ticker"] || !req.tools["ask_question"]) {
						t.Errorf("foreground tools changed: %v", req.tools)
					}
					if tc.only && tc.event == "shell" {
						checkTelegramCompletionTools(t, req)
					}
					var timerInputs []string
					for _, item := range req.items {
						if item.kind == "user" && strings.HasPrefix(item.text, "FlashClaw timer events (platform-generated") {
							timerInputs = append(timerInputs, item.text)
						}
					}
					if event == "timer" && len(timerInputs) == 1 {
						checkTickerEvents(t, timerInputs[0], 5)
					} else if event == "timer" || len(timerInputs) != 0 {
						t.Fatalf("unexpected live timer payload: %q", timerInputs)
					}
					if event == "shell" {
						checkLiveShellEvents(t, req, exit)
					} else {
						checkLiveShellEvents(t, req)
					}
				}
				req := waitTicker(t, ctx, requests)
				event := ""
				if tc.when == "first" {
					event = tc.event
				}
				checkRequest(req, event)
				if tc.when == "later" || tc.name == "dry checkpoints" {
					addEvent()
					req.reply <- tickerTestResponse{calls: []tickerTestCall{{"skills", "load_skill", `{"name":"fixture"}`}}}
					req = waitTicker(t, ctx, requests)
					checkRequest(req, tc.event)
				}
				queued := incoming{messageID: 19, text: "Next ordinary Telegram request"}
				if item.completion != nil {
					require.True(t, queue.enqueue(queued))
				}
				final := prose + "\n\n" + marker
				switch {
				case tc.silent:
					req.reply <- tickerTestResponse{text: final, calls: []tickerTestCall{{"silent", "do_nothing", `{"reason":"Fixture handled"}`}}}
				case tc.name == "superseded reply":
					next := update(2, 18, key.ThreadID, key.ChatID, 710, "Cancel the attachment request.").Message
					_, followUp, ok := route(next, key.ChatID, 710, 100, "", nil)
					if !ok || !queue.enqueue(followUp) {
						t.Fatal("did not admit the cancellation")
					}
					req.reply <- tickerTestResponse{text: final}
					req = waitTicker(t, ctx, requests)
					checkRequest(req, "")
					if last := req.items[len(req.items)-1]; last.kind != "user" || last.text != next.Text {
						t.Fatalf("newer input was not honored: %+v", last)
					}
					req.reply <- tickerTestResponse{text: prose}
				default:
					req.reply <- tickerTestResponse{text: final}
				}
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("turn did not finish")
				}
				if item.completion != nil {
					require.Equal(t, queued, queue.next())
				}
				want := []string{"text"}
				switch {
				case tc.silent:
					want = nil
				case tc.only:
					want = append(want, "notice")
				case tc.event != "":
					want = append(want, "file")
				case tc.name == "dry checkpoints":
					want = append(want, "file")
				}
				if !slices.Equal(deliveries, want) {
					t.Fatalf("deliveries = %v, want %v", deliveries, want)
				}
				require.Equal(t, tc.event == "shell", sawShellCompletion, "shell completion progress")
				_, turns := loadContextTestTurns(t, store, key)
				if len(turns) != 1 || (!tc.silent && turns[0].Assistant != prose) ||
					(tc.silent && turns[0].Assistant != "") {
					t.Fatalf("unexpected final history: %+v", turns)
				}
			})
		}
	}
}
