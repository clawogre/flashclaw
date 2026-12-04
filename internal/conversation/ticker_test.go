package conversation

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTickerDurationRepresentation(t *testing.T) {
	assert.Equal(t, 90*24*time.Hour, parseTickerDuration("90d"))
	assert.NotZero(t, parseTickerDuration("153722867m"))
	assert.Zero(t, parseTickerDuration("153722868m"))
	assert.Zero(t, parseTickerDuration("2562048h"))
	assert.Zero(t, parseTickerDuration("106752d"))
	assert.Zero(t, parseTickerDuration("18446744073709551616m"))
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
	expiresAt := now.Add(thirtyDays)
	want := Ticker{
		Name: cmd.Name, Description: cmd.Description, IntervalMinutes: int(thirtyDays / time.Minute),
		ExpiresAt: &expiresAt, NextAt: now.Add(thirtyDays),
	}
	require.Equal(t, []Ticker{want}, result.Tickers)
	require.Equal(t, []Ticker{want}, store.saves)

	for _, tc := range []struct {
		name, interval, expiresIn, message string
	}{
		{"interval above limit", "43201m", "30d", "interval must be 3m–30d, using a whole number followed by m, h or d"},
		{"permanent interval", "forever", "forever", "interval must be 3m–30d, using a whole number followed by m, h or d"},
		{"missing lifetime", "3m", "", "expires_in must be forever or a supported duration at least as long as the interval, using m, h or d"},
		{"invalid lifetime", "3m", "Forever", "expires_in must be forever or a supported duration at least as long as the interval, using m, h or d"},
		{"overflowing lifetime", "3m", "106752d", "expires_in must be forever or a supported duration at least as long as the interval, using m, h or d"},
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

func TestPermanentTickerResultAndClockBounds(t *testing.T) {
	store := &tickerSetRecorder{}
	cmd := TickerCommand{Action: "set", Name: "report", Interval: "7d", ExpiresIn: "forever", Description: "check report"}
	ctx := t.Context()
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	result, err := cmd.Execute(ctx, store, Key{}, now)
	require.NoError(t, err)
	require.Len(t, result.Tickers, 1)
	assert.Nil(t, result.Tickers[0].ExpiresAt)
	assert.Equal(t, now.Add(7*24*time.Hour), result.Tickers[0].NextAt)
	wire, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"expires_at":null`)

	_, err = cmd.Execute(ctx, store, Key{}, time.Unix(0, math.MaxInt64).Add(-time.Minute))
	require.ErrorContains(t, err, "outside the supported clock range")
	cmd.ExpiresIn = "106751d"
	_, err = cmd.Execute(ctx, store, Key{}, now)
	require.ErrorContains(t, err, "outside the supported clock range")
	require.Len(t, store.saves, 1)
}

type tickerSetRecorder struct {
	TickerStore
	saves []Ticker
}

func (s *tickerSetRecorder) SetTicker(_ context.Context, _ Key, ticker Ticker) error {
	s.saves = append(s.saves, ticker)
	return nil
}
