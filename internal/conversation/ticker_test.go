package conversation

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTickerDurationUpperBound(t *testing.T) {
	const thirtyDays = 30 * 24 * time.Hour
	assert.Equal(t, thirtyDays, parseTickerDuration("30d"))
	assert.Zero(t, parseTickerDuration("31d"))
	assert.Zero(t, parseTickerDuration("43201m"))
}

func TestTickerCommandSetDurationUpperBound(t *testing.T) {
	const thirtyDays = 30 * 24 * time.Hour
	ctx := t.Context()
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	key := Key{}
	store := &tickerSetRecorder{}
	cmd := TickerCommand{
		Action: "set", Name: "existing", Interval: "30d", ExpiresIn: "30d", Description: "original",
	}
	result, err := cmd.Execute(ctx, store, key, now)
	require.NoError(t, err)
	want := Ticker{
		Name: cmd.Name, Description: cmd.Description, IntervalMinutes: int(thirtyDays / time.Minute),
		ExpiresAt: now.Add(thirtyDays), NextAt: now.Add(thirtyDays),
	}
	require.Equal(t, []Ticker{want}, result.Tickers)
	require.Equal(t, []Ticker{want}, store.saves)

	for _, tc := range []struct {
		name, interval, expiresIn, message string
	}{
		{"interval above limit", "43201m", "30d", "interval must be 3m–30d, using a whole number followed by m, h or d"},
		{"lifetime above limit", "30d", "43201m", "expiration must be at least the interval and at most 30d, using m, h or d"},
		{"both above limit", "31d", "31d", "interval must be 3m–30d, using a whole number followed by m, h or d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := cmd
			invalid.Interval = tc.interval
			invalid.ExpiresIn = tc.expiresIn
			invalid.Description = "replacement"
			for _, name := range []string{"new", cmd.Name} {
				invalid.Name = name
				_, err := invalid.Execute(ctx, store, key, now)
				assert.EqualError(t, err, tc.message, "timer %q", name)
				assert.Equal(t, []Ticker{want}, store.saves, "timer %q", name)
			}
		})
	}
}

type tickerSetRecorder struct {
	TickerStore
	saves []Ticker
}

func (s *tickerSetRecorder) SetTicker(_ context.Context, _ Key, ticker Ticker) error {
	s.saves = append(s.saves, ticker)
	return nil
}
