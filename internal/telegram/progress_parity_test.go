package telegram

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/storage/sqlite/single/storetest"
	"flashclaw/internal/turnprogress/progresstest"
)

type parityProgressModel struct{ modelFunc }

func (parityProgressModel) Summarize(context.Context, string) (string, error) {
	return progresstest.Summary, nil
}

func TestPublicProgressFixtureOnTelegramWire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, channels := storetest.Open(t, t.TempDir())
		key := reasoningSummaryTestTopic
		store := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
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
		_, err := session.Reply(progress.observe(t.Context()), progresstest.Input)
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
		store, channels := storetest.Open(t, t.TempDir())
		identity := storetest.TelegramIdentity(key)
		bound := storetest.Bind(t, channels, identity, key).History
		scope, err := store.Lookup(t.Context(), identity, func(_ context.Context, candidate single.Identity) error {
			if candidate != identity {
				return single.ErrNotFound
			}
			return nil
		})
		require.NoError(t, err)
		for _, event := range progresstest.TimerBatch() {
			timer := conversation.Ticker{
				Name: event.Name, Description: event.Description, NextAt: event.ScheduledAt, IntervalMinutes: 3,
			}
			if event.Last {
				timer.ExpiresAt = &event.ScheduledAt
			}
			require.NoError(t, bound.SetTicker(t.Context(), key, timer))
			fired, err := store.FireTickers(t.Context(), scope, event.ScheduledAt, 1)
			require.NoError(t, err)
			require.Equal(t, 1, fired)
		}
		var events []conversation.TickerEvent
		prepare := bound.PrepareTickerTurn(func(_ int64, claimed []conversation.TickerEvent) {
			events = claimed
		})
		_, claim, err := prepare(t.Context(), key, 8)
		require.NoError(t, err)
		require.NotNil(t, claim)
		_, err = claim(t.Context())
		require.NoError(t, err)
		require.Len(t, events, 2)
		for i, expected := range progresstest.TimerBatch() {
			assertEvent := events[i]
			require.Positive(t, assertEvent.ID)
			expected.ID = assertEvent.ID
			require.Equal(t, expected, assertEvent)
		}
		require.True(t, time.Now().Equal(progresstest.TimerDisplayTime))
		tickers := newTopicTickers(bound, key, time.Now)
		ctx := context.WithValue(t.Context(), tickerTopicKey{}, tickers)
		progress := startTurnProgress(ctx, b, key)
		tickersIn(ctx).reportClaim(events)
		progress.finish()
		text := nextReasoningSummaryCall(t, calls, "sendMessage").Get("text")
		for len(calls) != 0 {
			text = nextReasoningSummaryCall(t, calls, "editMessageText").Get("text")
		}
		require.Equal(t, progresstest.TimerLines, text)
	})
}
