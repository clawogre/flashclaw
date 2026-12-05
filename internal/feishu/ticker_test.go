package feishu

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

const tickerFixtureIntervalMinutes = 3

func TestTickerDispatcherScopedPolling(t *testing.T) {
	ctx := t.Context()
	store, reader := openTickerFixture(t)
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	due := start.Add(time.Minute)
	now := start
	d := newTickerFixtureDispatcher(store, func() time.Time { return now })
	private := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	group := scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true})
	otherApp, otherOperator := private, private
	otherApp.AppID = "cli_other"
	otherOperator.UserOpenID = "ou_other"
	denied := []sqlite.FeishuMapping{
		setTickerFixture(t, d, otherApp, due),
		setTickerFixture(t, d, otherOperator, due),
	}
	// Fill an entire candidate page with unlisted groups, including the
	// same chat ID as the private mapping with a different chat kind.
	for i := range tickerCandidatePage {
		scope := group
		scope.ChatID = fmt.Sprintf("oc_denied%d", i)
		if i == 0 {
			scope.ChatID = private.ChatID
		}
		denied = append(denied, setTickerFixture(t, d, scope, due))
	}
	privateMapping := setTickerFixture(t, d, private, due)
	groupMapping := setTickerFixture(t, d, group, due)
	privateLane := make(chan tickerWake, 1)
	privateLane <- tickerWake{mapping: privateMapping} // Simulate a full lane.
	var attempted, accepted []sqlite.FeishuMapping
	d.tryWake = func(_ context.Context, wake tickerWake) bool {
		attempted = append(attempted, wake.mapping)
		if wake.mapping == privateMapping {
			select {
			case privateLane <- wake:
			default:
				return false
			}
		}
		accepted = append(accepted, wake.mapping)
		return true
	}

	cursor := d.poll(ctx, start, 0)
	require.Positive(t, cursor)
	require.Zero(t, d.poll(ctx, start, cursor))
	assert.Empty(t, attempted)
	assert.Empty(t, readTickerFixtureEvents(t, reader, privateMapping))
	assert.Empty(t, readTickerFixtureEvents(t, reader, groupMapping))

	now = due
	cursor = d.poll(ctx, start, 0)
	require.Positive(t, cursor)
	assert.Empty(t, attempted)
	require.Zero(t, d.poll(ctx, start, cursor))
	assert.Equal(t, []sqlite.FeishuMapping{privateMapping, groupMapping}, attempted)
	assert.Equal(t, []sqlite.FeishuMapping{groupMapping}, accepted)
	event := conversation.TickerEvent{Name: "reminder", Description: group.ChatID, ScheduledAt: due}
	for _, mapping := range []sqlite.FeishuMapping{privateMapping, groupMapping} {
		assert.Equal(t, []conversation.TickerEvent{event}, readTickerFixtureEvents(t, reader, mapping))
	}

	<-privateLane
	cursor = d.poll(ctx, start, 0)
	require.Zero(t, d.poll(ctx, start, cursor))
	assert.Equal(t, []sqlite.FeishuMapping{groupMapping, privateMapping, groupMapping}, accepted)
	for _, mapping := range []sqlite.FeishuMapping{privateMapping, groupMapping} {
		assert.Equal(t, []conversation.TickerEvent{event}, readTickerFixtureEvents(t, reader, mapping))
	}
	for _, mapping := range denied {
		assert.Empty(t, readTickerFixtureEvents(t, reader, mapping))
		list, err := store.ListTickers(ctx, mapping.Key, now)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, due, list[0].NextAt)
	}
}

func TestTickerDispatcherRestart(t *testing.T) {
	ctx := t.Context()
	store, reader := openTickerFixture(t)
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	interval := tickerFixtureIntervalMinutes * time.Minute
	before := start.Add(-interval)
	now := start
	d := newTickerFixtureDispatcher(store, func() time.Time { return now })
	mapping := setTickerFixture(t, d, scopeFor(fixtureConfig, incoming{chat: "oc_private"}), before)
	timers, err := store.BindFeishuTickers(ctx, mapping.Key, mapping.Scope, d.authorize)
	require.NoError(t, err)
	n, err := timers.FireTickers(ctx, before, 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	announced, err := timers.AnnounceTickerEvents(ctx, mapping.Key, 1)
	require.NoError(t, err)
	require.Len(t, announced, 1)
	require.NoError(t, timers.SetTicker(ctx, mapping.Key, conversation.Ticker{
		Name: "expired", IntervalMinutes: tickerFixtureIntervalMinutes, NextAt: before, ExpiresAt: &before,
	}))

	var wakes []sqlite.FeishuMapping
	d.tryWake = func(_ context.Context, wake tickerWake) bool {
		wakes = append(wakes, wake.mapping)
		return true
	}
	// The first page is handled after boot. Recovery still uses the fixed
	// cutoff, skipping the deadline exactly at startup and firing the next.
	now = start.Add(interval)
	require.Zero(t, d.poll(ctx, start, 0))
	assert.Equal(t, []sqlite.FeishuMapping{mapping}, wakes)
	want := []conversation.TickerEvent{
		{Name: "reminder", Description: "oc_group", ScheduledAt: before, Announced: true},
		{Name: "reminder", Description: "oc_group", ScheduledAt: now},
	}
	assert.Equal(t, want, readTickerFixtureEvents(t, reader, mapping))
	list, err := timers.ListTickers(ctx, mapping.Key, before)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, now.Add(interval), list[0].NextAt)
}

func TestTickerDispatcherRechecksAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name          string
		allowedChecks int
		pending       bool
	}{
		{name: "revoked after discovery", allowedChecks: 1},
		{name: "revoked before wake", allowedChecks: 4, pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, reader := openTickerFixture(t)
			start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			due := start.Add(time.Minute)
			d := newTickerFixtureDispatcher(store, func() time.Time { return due })
			mapping := setTickerFixture(t, d, scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true}), due)
			authorize := d.authorizeScope
			checks := 0
			d.authorizeScope = func(ctx context.Context, scope sqlite.FeishuScope) bool {
				checks++
				return checks <= tc.allowedChecks && authorize(ctx, scope)
			}
			d.tryWake = func(context.Context, tickerWake) bool {
				t.Error("revoked lane received a wake")
				return false
			}
			require.Zero(t, d.poll(ctx, start, 0))
			assert.Equal(t, tc.pending, len(readTickerFixtureEvents(t, reader, mapping)) > 0)
		})
	}
}

func TestTickerDispatcherStopsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, reader := openTickerFixture(t)
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	due := start.Add(time.Minute)
	now := start
	d := newTickerFixtureDispatcher(store, func() time.Time {
		at := now
		now = due
		return at
	})
	first := setTickerFixture(t, d, scopeFor(fixtureConfig, incoming{chat: "oc_private"}), due)
	second := setTickerFixture(t, d, scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true}), due)
	d.tryWake = func(_ context.Context, wake tickerWake) bool {
		assert.Equal(t, first, wake.mapping)
		cancel()
		return false
	}
	d.run(ctx)
	assert.Len(t, readTickerFixtureEvents(t, reader, first), 1)
	assert.Empty(t, readTickerFixtureEvents(t, reader, second))
}

func newTickerFixtureDispatcher(store *sqlite.Store, now func() time.Time) tickerDispatcher {
	logger := zap.NewNop()
	history := NewHistory(store, fixtureConfig, logger)
	return tickerDispatcher{
		store: store, app: fixtureConfig.AppID, operator: fixtureConfig.UserOpenID,
		authorizeScope: history.authorize, now: now, logger: logger,
	}
}

func openTickerFixture(t *testing.T) (*sqlite.Store, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store, err := sqlite.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	reader, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reader.Close()) })
	return store, reader
}

func setTickerFixture(t *testing.T, d tickerDispatcher, scope sqlite.FeishuScope, due time.Time) sqlite.FeishuMapping {
	t.Helper()
	ctx := t.Context()
	key, err := d.store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	// Seed historical scopes independently of this dispatcher's current access.
	timers, err := d.store.BindFeishuTickers(ctx, key, scope, func(_ context.Context, got sqlite.FeishuScope) bool {
		return got == scope
	})
	require.NoError(t, err)
	require.NoError(t, timers.SetTicker(ctx, key, conversation.Ticker{
		Name: "reminder", Description: "oc_group", IntervalMinutes: tickerFixtureIntervalMinutes, NextAt: due,
	}))
	return sqlite.FeishuMapping{Key: key, Scope: scope}
}

func readTickerFixtureEvents(t *testing.T, reader *sql.DB, mapping sqlite.FeishuMapping) []conversation.TickerEvent {
	t.Helper()
	// Inspect the durable rows without consuming or announcing them.
	rows, err := reader.QueryContext(t.Context(), `
		SELECT name, description, scheduled_at, announced FROM session_ticker_events
		WHERE chat_id = ? AND thread_id = ? ORDER BY scheduled_at, id`, mapping.Key.ChatID, mapping.Key.ThreadID)
	require.NoError(t, err)
	defer rows.Close()
	var events []conversation.TickerEvent
	for rows.Next() {
		var event conversation.TickerEvent
		var scheduledAt int64
		require.NoError(t, rows.Scan(&event.Name, &event.Description, &scheduledAt, &event.Announced))
		event.ScheduledAt = time.Unix(0, scheduledAt).UTC()
		events = append(events, event)
	}
	require.NoError(t, rows.Err())
	return events
}
