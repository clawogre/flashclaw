package telegram

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

func TestTickerCommandRoutingAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name, token string
		edit        func(*models.Message)
		routed      bool
	}{
		{name: "standalone", token: "/tickers", routed: true},
		{name: "addressed to this bot", token: "/tickers@FlashClaw_Alias_Bot", routed: true},
		{name: "another bot", token: "/tickers@another_bot"},
		{name: "legacy alias", token: "/ticker"},
		{name: "legacy set", token: "/ticker", edit: func(m *models.Message) { m.Text += " set report 5m 1h fixture" }},
		{name: "arguments", token: "/tickers", edit: func(m *models.Message) { m.Text += " remove report" }},
		{name: "wrong user", token: "/tickers", edit: func(m *models.Message) { m.From.ID++ }},
		{name: "forwarded", token: "/tickers", edit: func(m *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }},
		{name: "quoted", token: "/tickers", edit: func(m *models.Message) {
			m.Entities = append(m.Entities, models.MessageEntity{Type: models.MessageEntityTypeBlockquote, Length: len(m.Text)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
				t.Errorf("unexpected Telegram method %s", method)
				w.WriteHeader(http.StatusBadRequest)
			})
			b, err := bot.New(contextTestToken, append(opts, bot.WithNotAsyncHandlers())...)
			require.NoError(t, err)
			var got incoming
			var routed bool
			registerContextCommands(b, func(b *bot.Bot, u *models.Update, cmd contextCommand) {
				_, got, routed = route(u.Message, tickerTestKey.ChatID, 9, b.ID(), cmd, nil)
			})
			u := commandUpdate(21, tickerTestKey.ThreadID, tickerTestKey.ChatID, 9, tc.token)
			u.Message.Entities[0].Length = len(tc.token)
			if tc.edit != nil {
				tc.edit(u.Message)
			}
			b.ProcessUpdate(t.Context(), &u)
			if routed != tc.routed || routed && (got.command != commandTicker || got.text != "") {
				t.Fatalf("command = %+v, routed = %v", got, routed)
			}
		})
	}

	t.Run("topic commands", func(t *testing.T) {
		store := openContextTestStore(t)
		other := conversation.Key{ChatID: tickerTestKey.ChatID, ThreadID: 43}
		seedTicker(t, store, other)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		model := modelFunc(func(context.Context, []conversation.Message) (string, error) {
			t.Error("a management command went to the model")
			return "unexpected model call", nil
		})
		queue, outputs, _ := startTickerTopic(t, ctx, model, store, store)
		require.True(t, queue.enqueue(incoming{command: commandTicker}))
		checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendMessage", "当前话题没有定时器。", "")

		seedTicker(t, store, tickerTestKey)
		require.True(t, queue.enqueue(incoming{command: commandTicker}))
		got := waitTicker(t, ctx, outputs)
		require.Equal(t, "sendMessage", got.method)
		require.True(t, strings.HasPrefix(got.form.Get("text"), "当前话题的定时器\n\nreport · 5m · "+tickerTestDescription))
		require.Empty(t, outputs)

	})
}

func TestTickerSessionResetAndCompaction(t *testing.T) {
	for _, command := range []contextCommand{commandNew, commandCompact} {
		t.Run(string(command), func(t *testing.T) {
			store := openContextTestStore(t)
			seedTicker(t, store, tickerTestKey)
			other := conversation.Key{ChatID: tickerTestKey.ChatID, ThreadID: 43}
			seedTicker(t, store, other)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			requests := make(chan []conversation.Message, 4)
			release := make(chan struct{})
			model := contextTestModel{
				modelFunc: func(ctx context.Context, messages []conversation.Message) (string, error) {
					requests <- messages
					if messages[len(messages)-1].Content == "foreground request" {
						select {
						case <-release:
						case <-ctx.Done():
							return "", ctx.Err()
						}
						return "foreground answer with enough text to save in the summary", nil
					}
					return "answer after command", nil
				},
				summarize: func(ctx context.Context, transcript string) (string, error) {
					if strings.Contains(transcript, "FlashClaw timer events") || tools.ForTurn(ctx, nil) != nil {
						t.Errorf("compaction was tasked with a live event: %q", transcript)
					}
					return "summary", nil
				},
			}
			queue, outputs, tickers := startTickerTopic(t, ctx, model, store, store)
			queue.enqueue(incoming{messageID: 1, text: "foreground request"})
			waitTicker(t, ctx, requests)
			at := tickerTestStart.Add(5 * time.Minute)
			pollTestTicker(t, ctx, tickers, at)
			checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendMessage", tickerTestTrigger, "")
			queue.enqueue(incoming{command: command})
			close(release)
			checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendRichMessage", "foreground answer with enough text to save in the summary", "")
			if command == commandNew {
				checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendMessage", "已开启新对话。", "")
				// A scheduler wake already read before the reset may arrive late.
				tickers.notify()
				queue.enqueue(incoming{messageID: 2, text: "new conversation"})
				if got := waitTicker(t, ctx, requests); len(got) != 1 || got[0].Content != "new conversation" {
					t.Fatalf("old timer or history crossed /new: %+v", got)
				}
			} else {
				if got := waitTicker(t, ctx, requests); len(got) != 2 || !strings.Contains(got[0].Content, "summary") {
					t.Fatalf("compacted timer request = %+v", got)
				} else {
					checkTickerEvents(t, got[1].Content, 5)
				}
			}
			timers, err := store.ListTickers(ctx, tickerTestKey, at)
			if err != nil || (len(timers) != 0) != (command == commandCompact) {
				t.Fatalf("timers after /%s = %+v, %v", command, timers, err)
			}
			if events, err := store.TakeTickerEvents(ctx, other, 8); err != nil || len(events) != 1 || !events[0].ScheduledAt.Equal(at) {
				t.Fatalf("other topic events = %+v, %v", events, err)
			}
		})
	}
}

func TestTickerBootDispatchesAnnouncedEventWithoutTelegramUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	store := openContextTestStore(t)
	cmd := conversation.TickerCommand{Action: "set", Name: "report", Interval: "5m", ExpiresIn: "5m", Description: tickerTestDescription}
	setAt := time.Now().Add(-6 * time.Minute)
	if _, err := cmd.Execute(ctx, store, tickerTestKey, setAt); err != nil {
		t.Fatal(err)
	}
	if n, err := store.FireTickers(ctx, tickerTestKey.ChatID, setAt.Add(5*time.Minute), 8); n != 1 || err != nil {
		t.Fatalf("seed event = %d, %v", n, err)
	}
	if events, err := store.AnnounceTickerEvents(ctx, tickerTestKey, 1); len(events) != 1 || err != nil {
		t.Fatalf("seed attempted alert = %+v, %v", events, err)
	}
	outputs := make(chan contextTestOutput, 8)
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		switch method {
		case "setMyCommands":
			telegramOK(w, true)
		case "getUpdates":
			<-r.Context().Done()
			telegramOK(w, []models.Update{})
		default:
			contextTestReply(t, w, r, method, outputs)
		}
	})
	provider := modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
		if len(messages) != 1 || !strings.Contains(messages[0].Content, setAt.Add(5*time.Minute).UTC().Format(time.RFC3339Nano)) {
			t.Errorf("resumed timer input = %+v", messages)
		}
		return "resumed timer answer", nil
	})
	done := make(chan error, 1)
	recovery := &tickerStartupFault{Store: store}
	go func() {
		done <- run(ctx, contextTestToken, []int64{tickerTestKey.ChatID}, 9, provider, recovery, zap.NewNop(), t.TempDir(), opts...)
	}()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendMessage", tickerTestProcessing+"\n⏹️ 终止定时器 report", "")
	checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendRichMessage", "resumed timer answer", "")
	if recovery.attempts.Load() != 2 {
		t.Fatalf("startup recovery attempts = %d", recovery.attempts.Load())
	}
}

type tickerStartupFault struct {
	*sqlite.Store
	attempts atomic.Int32
}

func (s *tickerStartupFault) ResumeTickers(ctx context.Context, chatID int64, now time.Time, limit int) ([]int, error) {
	if s.attempts.Add(1) == 1 {
		return nil, errors.New("temporary startup fixture failure")
	}
	return s.Store.ResumeTickers(ctx, chatID, now, limit)
}
