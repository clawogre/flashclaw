package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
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
		database, channels := storetest.Open(t, t.TempDir())
		lane := bindTestLane(t, database, channels, tickerTestKey)
		store := lane.History
		other := conversation.Key{ChatID: tickerTestKey.ChatID, ThreadID: 43}
		otherLane := bindTestLane(t, database, channels, other)
		seedTicker(t, otherLane.History, other)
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
		permanent := conversation.TickerCommand{
			Action: "set", Name: "weekly", Interval: "7d", ExpiresIn: "forever", Description: "📋 Weekly report",
		}
		_, err := permanent.Execute(ctx, store, tickerTestKey, tickerTestStart)
		require.NoError(t, err)
		require.True(t, queue.enqueue(incoming{command: commandTicker}))
		got := waitTicker(t, ctx, outputs)
		require.Equal(t, "sendMessage", got.method)
		assert.Equal(t, strconv.FormatInt(tickerTestKey.ChatID, 10), got.form.Get("chat_id"))
		assert.Equal(t, strconv.Itoa(tickerTestKey.ThreadID), got.form.Get("message_thread_id"))
		assert.Empty(t, got.form.Get("parse_mode"))
		assert.Empty(t, got.form.Get("reply_markup"))
		const prefix = "🗓️ 当前话题的定时器（2 个）\n\nreport\n间隔：每 5 分钟\n下次：今天 18:05\n到期：今天 19:00\n\n"
		weekly := prefix + tickerTestDescription + "\n\nweekly\n间隔：每 10080 分钟\n下次：" +
			tickerTestStart.Add(7*24*time.Hour).In(turnprogress.BeijingLocation).Format("2006-01-02 15:04") + "\n到期时间：永久\n\n"
		assert.Equal(t, weekly+permanent.Description, got.form.Get("text"))
		var entities []models.MessageEntity
		require.NoError(t, json.Unmarshal([]byte(got.form.Get("entities")), &entities))
		assert.Equal(t, []models.MessageEntity{{
			Type:   models.MessageEntityTypeExpandableBlockquote,
			Offset: len(utf16.Encode([]rune(prefix))),
			Length: len(utf16.Encode([]rune(tickerTestDescription))),
		}, {
			Type:   models.MessageEntityTypeExpandableBlockquote,
			Offset: len(utf16.Encode([]rune(weekly))),
			Length: len(utf16.Encode([]rune(permanent.Description))),
		}}, entities)
		require.Empty(t, outputs)
	})
}

func TestFormatTickerList(t *testing.T) {
	t.Run("Beijing dates and literal description", func(t *testing.T) {
		now := time.Date(2026, 12, 2, 16, 10, 0, 0, time.UTC)
		const description = "🔍 *检查* <report> & [原文](https://example.invalid) >"
		expiresAt := time.Date(2027, 1, 1, 15, 22, 47, 0, time.UTC)
		reply := formatTickerList([]conversation.Ticker{{
			Name:            "report",
			IntervalMinutes: 30,
			NextAt:          time.Date(2026, 12, 3, 15, 52, 24, 0, time.UTC),
			ExpiresAt:       &expiresAt,
			Description:     description,
		}}, now)
		const prefix = "🗓️ 当前话题的定时器（1 个）\n\nreport\n间隔：每 30 分钟\n下次：今天 23:52\n到期：2027-01-01 23:22\n\n"
		assert.Equal(t, prefix+description, reply.text)
		assert.Equal(t, []models.MessageEntity{{
			Type:   models.MessageEntityTypeExpandableBlockquote,
			Offset: len(utf16.Encode([]rune(prefix))),
			Length: len(utf16.Encode([]rune(description))),
		}}, reply.entities)
	})

	t.Run("literal maximum-length command across replies", func(t *testing.T) {
		const start = "  # *fixture* 🕐\n"
		command := start + strings.Repeat(" ", conversation.MaxTickerShellCommandBytes-len(start))
		reply := formatTickerList([]conversation.Ticker{{
			Name: "report", Description: "fixture", Command: &command,
		}}, tickerTestStart)
		require.Empty(t, reply.entities)
		var joined strings.Builder
		var parts int
		for part := range chatcommands.TickerReplyParts(reply.text) {
			require.LessOrEqual(t, utf16Units(part), conversation.MaxTextUnits)
			if parts != 0 {
				var ok bool
				part, ok = strings.CutPrefix(part, "（续）\n")
				require.True(t, ok)
			}
			joined.WriteString(part)
			parts++
		}
		require.Equal(t, 2, parts)
		_, got, ok := strings.Cut(joined.String(), "\n命令：\n")
		require.True(t, ok)
		assert.Equal(t, command, got)
	})

	t.Run("full topic with maximum length descriptions", func(t *testing.T) {
		now := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
		tickers := make([]conversation.Ticker, conversation.MaxTickers)
		var want strings.Builder
		fmt.Fprintf(&want, "🗓️ 当前话题的定时器（%d 个）", len(tickers))
		expectedEntities := make([]models.MessageEntity, 0, len(tickers))
		for i := range tickers {
			name := fmt.Sprintf("timer-%026d", i)
			description := strings.Repeat(string(rune('😀'+i)), 200)
			at := now.Add(30 * 24 * time.Hour)
			tickers[i] = conversation.Ticker{
				Name: name, IntervalMinutes: 43200, NextAt: at, ExpiresAt: &at, Description: description,
			}
			fmt.Fprintf(&want, "\n\n%s\n间隔：每 43200 分钟\n下次：2027-01-03 00:00\n到期：2027-01-03 00:00\n\n", name)
			expectedEntities = append(expectedEntities, models.MessageEntity{
				Type:   models.MessageEntityTypeExpandableBlockquote,
				Offset: len(utf16.Encode([]rune(want.String()))),
				Length: 400,
			})
			want.WriteString(description)
		}
		reply := formatTickerList(tickers, now)
		assert.Equal(t, want.String(), reply.text)
		assert.Equal(t, expectedEntities, reply.entities)
		assert.LessOrEqual(t, len(utf16.Encode([]rune(reply.text))), conversation.MaxTextUnits)
	})
}

func TestTickerSessionResetAndCompaction(t *testing.T) {
	for _, command := range []contextCommand{commandNew, commandCompact} {
		t.Run(string(command), func(t *testing.T) {
			database, channels := storetest.Open(t, t.TempDir())
			lane := bindTestLane(t, database, channels, tickerTestKey)
			store := lane.History
			cmd := conversation.TickerCommand{
				Action: "set", Name: "report", Interval: "5m", ExpiresIn: "forever", Description: tickerTestDescription,
			}
			_, err := cmd.Execute(t.Context(), store, tickerTestKey, tickerTestStart)
			require.NoError(t, err)
			other := conversation.Key{ChatID: tickerTestKey.ChatID, ThreadID: 43}
			otherLane := bindTestLane(t, database, channels, other)
			seedTicker(t, otherLane.History, other)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			requests := make(chan []conversation.Message, 4)
			release := make(chan struct{})
			model := contextTestModel{
				modelFunc: func(ctx context.Context, messages []conversation.Message) (string, error) {
					messages, err := prepareTestTimerRequest(ctx, messages)
					if err != nil {
						return "", err
					}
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
			pollTestTicker(t, ctx, lane, tickers, at)
			otherLane.fire(t, ctx, at, 1, 1)
			checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendRichMessage", tickerTestTrigger, "")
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
			if events, err := database.TickerEvents(ctx, otherLane.scope, 8, false); err != nil || len(events) != 1 || events[0].ScheduledAt != at.UnixNano() {
				t.Fatalf("other topic events = %+v, %v", events, err)
			}
		})
	}
}

func TestTickerBootDispatchesAnnouncedEventWithoutTelegramUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	dir := t.TempDir()
	database, channels := storetest.Open(t, dir)
	key := conversation.Key{ChatID: -40, ThreadID: 42}
	const user = 9
	store := bindTestTopic(t, channels, user, key).History
	scope, err := lookupTestTopic(ctx, database, user, key)
	require.NoError(t, err)
	cmd := conversation.TickerCommand{Action: "set", Name: "report", Interval: "5m", ExpiresIn: "5m", Description: tickerTestDescription}
	setAt := time.Now().Add(-6 * time.Minute)
	if _, err := cmd.Execute(ctx, store, key, setAt); err != nil {
		t.Fatal(err)
	}
	if n, err := database.FireTickers(ctx, scope, setAt.Add(5*time.Minute), 8); n != 1 || err != nil {
		t.Fatalf("seed event = %d, %v", n, err)
	}
	if events, err := store.AnnounceTickerEvents(ctx, key, 1); len(events) != 1 || err != nil {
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
	provider := testTimerModel{func(_ context.Context, messages []conversation.Message) (string, error) {
		if len(messages) != 1 || !strings.Contains(messages[0].Content, setAt.Add(5*time.Minute).UTC().Format(time.RFC3339Nano)) {
			t.Errorf("resumed timer input = %+v", messages)
		}
		return "resumed timer answer", nil
	}}
	done := make(chan error, 1)
	go func() {
		done <- RunScoped(ctx, contextTestToken, []int64{key.ChatID}, user, provider, channels, zap.NewNop(), dir, "", opts...)
	}()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	checkTickerProgress(t, waitTicker(t, ctx, outputs), "sendRichMessage", tickerTestProcessing+"\n⏹️ 终止定时器 report", "")
	checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendRichMessage", "resumed timer answer", "")
	rows, err := database.History(ctx, scope, 0, 1<<63-1, 2)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	pending, err := store.HasPendingTickerEvents(ctx, key)
	require.NoError(t, err)
	assert.False(t, pending)
}
