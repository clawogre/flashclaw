package telegram

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/turnprogress/progresstest"
)

type parityProgressModel struct{ modelFunc }

func (parityProgressModel) Summarize(context.Context, string) (string, error) {
	return progresstest.Summary, nil
}

func TestPublicProgressFixtureOnTelegramWire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "history.sqlite3"))
		require.NoError(t, err)
		defer func() { require.NoError(t, store.Close()) }()
		progresstest.Seed(t, store, reasoningSummaryTestTopic)
		registry := progresstest.Registry(t)
		b, calls := newReasoningSummaryTestBot(t, nil)
		progresstest.Align()
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		session := conversation.New(parityProgressModel{func(ctx context.Context, _ []conversation.Message) (string, error) {
			if err := progresstest.Report(ctx, registry); err != nil {
				return "", err
			}
			time.Sleep(2 * time.Second)
			return progresstest.Finish(ctx), nil
		}}, store, reasoningSummaryTestTopic)
		_, err = session.Reply(progress.observe(t.Context()), progresstest.Input)
		progress.finish()
		require.NoError(t, err)

		first := nextReasoningSummaryCall(t, calls, "sendMessage")
		require.Equal(t, "42", first.Get("message_thread_id"))
		require.NotEmpty(t, first.Get("text"))
		// The next refresh and the finish flush may publish separately.
		last := first.Get("text")
		for len(calls) != 0 {
			last = nextReasoningSummaryCall(t, calls, "editMessageText").Get("text")
		}
		require.Equal(t, progresstest.Live(t)+"\n08:01:01 "+progresstest.Last, last)
	})
}

func TestTelegramClaimedTimerProgressParity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		key := reasoningSummaryTestTopic
		store := openContextTestStore(t)
		for _, event := range progresstest.TimerBatch() {
			timer := conversation.Ticker{
				Name: event.Name, Description: event.Description, NextAt: event.ScheduledAt, IntervalMinutes: 3,
			}
			if event.Last {
				timer.ExpiresAt = &event.ScheduledAt
			}
			require.NoError(t, store.SetTicker(t.Context(), key, timer))
			fired, err := store.FireTickers(t.Context(), key.ChatID, event.ScheduledAt, 1)
			require.NoError(t, err)
			require.Equal(t, 1, fired)
		}
		events, err := store.TakeTickerEvents(t.Context(), key, 8)
		require.NoError(t, err)
		require.Len(t, events, 2)
		for i, expected := range progresstest.TimerBatch() {
			assertEvent := events[i]
			require.Positive(t, assertEvent.ID)
			expected.ID = assertEvent.ID
			require.Equal(t, expected, assertEvent)
		}
		require.True(t, time.Now().Equal(progresstest.TimerDisplayTime))
		ctx := withTopicTickers(t.Context(), store, key, time.Now)
		progress := startTurnProgress(ctx, b, key)
		for _, event := range events {
			tickersIn(ctx).start(&tickerNotice{event: event})
		}
		progress.finish()
		text := nextReasoningSummaryCall(t, calls, "sendMessage").Get("text")
		for len(calls) != 0 {
			text = nextReasoningSummaryCall(t, calls, "editMessageText").Get("text")
		}
		require.Equal(t, progresstest.TimerLines, text)
	})
}
