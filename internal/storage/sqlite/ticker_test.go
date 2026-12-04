package sqlite

import (
	"database/sql"
	"io/fs"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func TestTickerRestartKeepsFutureAndUnclaimedEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	var s *Store
	ctx := t.Context()
	announced := conversation.Key{ChatID: -30, ThreadID: 11}
	undispatched := conversation.Key{ChatID: -30, ThreadID: 12}
	claimed := conversation.Key{ChatID: -30, ThreadID: 13}
	expired := conversation.Key{ChatID: -30, ThreadID: 14}
	other := conversation.Key{ChatID: -31, ThreadID: 12}
	t.Run("live", func(t *testing.T) {
		s = openTestStore(t, path)
		for _, key := range []conversation.Key{announced, undispatched, claimed, expired, other} {
			lifetime := "1h"
			if key == expired {
				lifetime = "5m"
			}
			cmd := conversation.TickerCommand{Action: "set", Name: "jobs", Interval: "5m", ExpiresIn: lifetime, Description: "check jobs"}
			if _, err := cmd.Execute(ctx, s, key, start); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := s.FireTickers(ctx, announced.ChatID, start.Add(5*time.Minute-time.Nanosecond), 32); err != nil || n != 0 {
			t.Fatalf("early firing = %d, %v", n, err)
		}
		if n, err := s.FireTickers(ctx, announced.ChatID, start.Add(5*time.Minute), 32); err != nil || n != 4 {
			t.Fatalf("firing = %d, %v", n, err)
		}
		if events, err := s.AnnounceTickerEvents(ctx, announced, 32); err != nil || len(events) != 1 || !events[0].Announced {
			t.Fatalf("progress announcements = %+v, %v", events, err)
		}
		if events, err := s.AnnounceTickerEvents(ctx, announced, 32); err != nil || len(events) != 0 {
			t.Fatalf("duplicate progress announcements = %+v, %v", events, err)
		}
		if events, err := s.TakeTickerEvents(ctx, claimed, 32); err != nil || len(events) != 1 {
			t.Fatalf("claimed events = %+v, %v", events, err)
		}
	})
	t.Run("restart", func(t *testing.T) {
		s = openTestStore(t, path)
		now := start.Add(20 * time.Minute)
		threads, err := s.ResumeTickers(ctx, announced.ChatID, now, 32)
		want := []int{announced.ThreadID, undispatched.ThreadID, expired.ThreadID}
		if err != nil || !slices.Equal(threads, want) {
			t.Fatalf("resumed topics = %v, %v; want %v", threads, err, want)
		}
		if events, err := s.TakeTickerEvents(ctx, claimed, 32); err != nil || len(events) != 0 {
			t.Fatalf("replayed a claimed event: %+v, %v", events, err)
		}
		for _, key := range []conversation.Key{announced, undispatched, expired} {
			events, err := s.TakeTickerEvents(ctx, key, 32)
			if err != nil || len(events) != 1 || !events[0].ScheduledAt.Equal(start.Add(5*time.Minute)) || events[0].Announced != (key == announced) {
				t.Fatalf("lost the emitted event for %v: %+v, %v", key, events, err)
			}
		}
		if timers, err := s.ListTickers(ctx, expired, now); err != nil || len(timers) != 0 {
			t.Fatalf("expired timers = %+v, %v", timers, err)
		}
		if timers, err := s.ListTickers(ctx, other, now); err != nil || len(timers) != 1 || !timers[0].NextAt.Equal(start.Add(5*time.Minute)) {
			t.Fatalf("another chat's timers = %+v, %v", timers, err)
		}
		if n, err := s.FireTickers(ctx, announced.ChatID, now, 32); err != nil || n != 0 {
			t.Fatalf("caught up downtime fires: %d, %v", n, err)
		}
		if n, err := s.FireTickers(ctx, announced.ChatID, now.Add(5*time.Minute), 32); err != nil || n != 3 {
			t.Fatalf("first future fires = %d, %v", n, err)
		}
	})
}

func TestTickerBacklogIsBoundedAndDrainsInOrder(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	ctx := t.Context()
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	now := start.Add(24 * time.Hour)
	busy := conversation.Key{ChatID: 19, ThreadID: 1}
	other := conversation.Key{ChatID: 19, ThreadID: 2}
	cmd := conversation.TickerCommand{Action: "set", Name: "job", Interval: "5m", ExpiresIn: "1d", Description: "check a report"}
	if _, err := cmd.Execute(ctx, store, busy, start); err != nil {
		t.Fatal(err)
	}
	cmd.ExpiresIn = "5m"
	if _, err := cmd.Execute(ctx, store, other, now.Add(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, err := store.FireTickers(ctx, busy.ChatID, now, 64); n != 64 || err != nil {
		t.Fatalf("first batch = %d, %v", n, err)
	}
	if events, err := store.TakeTickerEvents(ctx, other, 8); len(events) != 1 || err != nil || !events[0].ScheduledAt.Equal(now) {
		t.Fatalf("large backlog blocked another topic: %+v, %v", events, err)
	}
	total := 63
	for total < maxPendingTickerEvents {
		n, err := store.FireTickers(ctx, busy.ChatID, now, 64)
		if n == 0 || err != nil {
			t.Fatalf("fill batch = %d, %v at %d events", n, err, total)
		}
		total += n
	}
	if n, err := store.FireTickers(ctx, busy.ChatID, now, 64); n != 0 || err != nil || total != maxPendingTickerEvents {
		t.Fatalf("full backlog allowed %d more at %d events: %v", n, total, err)
	}
	first, err := store.TakeTickerEvents(ctx, busy, 128)
	if len(first) != 128 || err != nil {
		t.Fatalf("first claim = %d, %v", len(first), err)
	}
	const slots = 288
	if n, err := store.FireTickers(ctx, busy.ChatID, now, 64); n != slots-maxPendingTickerEvents || err != nil {
		t.Fatalf("deferred slots = %d, %v", n, err)
	}
	remaining, err := store.TakeTickerEvents(ctx, busy, maxPendingTickerEvents)
	events := append(first, remaining...)
	if len(events) != slots || err != nil {
		t.Fatalf("live slots = %d, %v", len(events), err)
	}
	for i, event := range events {
		require.Equal(t, i == slots-1, event.Last)
		if want := start.Add(time.Duration(i+1) * 5 * time.Minute); !event.ScheduledAt.Equal(want) {
			t.Fatalf("slot %d = %v, want %v", i, event.ScheduledAt, want)
		}
	}
}

func TestTickerDurationAndClockBounds(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	key := conversation.Key{ChatID: 19}
	start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, interval, life string
		wantLife             time.Duration
		now                  time.Time
		valid                bool
	}{
		{"exact limits", "3m", "30d", 30 * 24 * time.Hour, start, true},
		{"exact final deadline", "30d", "30d", 30 * 24 * time.Hour, start, true},
		{"long lifetime", "7d", "90d", 90 * 24 * time.Hour, start, true},
		{"above maximum", "43201m", "90d", 0, start, false},
		{"below minimum", "2m", "30d", 0, start, false},
		{"expired before first slot", "1h", "59m", 0, start, false},
		{"overflowing input", "99999999999999999999d", "30d", 0, start, false},
		{"five digit duration out of range", "5m", "99999d", 0, start, false},
		{"unrepresentable deadline", "5m", "5m", 0, time.Unix(0, math.MaxInt64).Add(-time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := conversation.TickerCommand{Action: "set", Name: "bounds", Interval: tc.interval, ExpiresIn: tc.life, Description: "check time bounds"}
			got, err := cmd.Execute(t.Context(), store, key, tc.now)
			if (err == nil) != tc.valid {
				t.Fatalf("set = %+v, %v", got, err)
			}
			if tc.valid && (len(got.Tickers) != 1 || got.Tickers[0].NextAt.Sub(start) < 3*time.Minute || got.Tickers[0].ExpiresAt.Sub(start) != tc.wantLife) {
				t.Fatalf("valid schedule = %+v", got)
			}
		})
	}
}

func TestTickerMinimumIntervalMigration(t *testing.T) {
	ctx := t.Context()
	conn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "history.sqlite3"))
	require.NoError(t, err)
	defer conn.Close()
	migrations, err := fs.Sub(migrationFiles, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	require.NoError(t, err)
	if _, err := provider.UpTo(ctx, 13); err != nil {
		t.Fatal(err)
	}
	store := &Store{conn: conn, q: db.New(conn)}
	key := conversation.Key{ChatID: -100, ThreadID: 3}
	start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	legacy := conversation.TickerCommand{Action: "set", Name: "legacy", Interval: "5m", ExpiresIn: "1h", Description: "existing schedule"}
	if _, err := legacy.Execute(ctx, store, key, start); err != nil {
		t.Fatal(err)
	}
	// Seed one announced and one unannounced event using the version 13 schema.
	for i, minute := range []time.Duration{5, 10} {
		_, err := conn.ExecContext(ctx, `INSERT INTO session_ticker_events
			(chat_id, thread_id, name, description, scheduled_at, announced) VALUES (?, ?, ?, ?, ?, ?)`,
			key.ChatID, key.ThreadID, legacy.Name, legacy.Description, start.Add(minute*time.Minute).UnixNano(), 1-i)
		require.NoError(t, err)
	}
	_, err = conn.ExecContext(ctx, "UPDATE session_tickers SET next_at = ? WHERE chat_id = ? AND thread_id = ?",
		start.Add(15*time.Minute).UnixNano(), key.ChatID, key.ThreadID)
	require.NoError(t, err)
	expiresAt := start.Add(time.Hour)
	wantSchedule := conversation.Ticker{
		Name: "legacy", Description: "existing schedule", IntervalMinutes: 5,
		ExpiresAt: &expiresAt, NextAt: start.Add(15 * time.Minute),
	}
	if _, err := provider.UpTo(ctx, 14); err != nil {
		t.Fatal(err)
	}
	got, err := store.ListTickers(ctx, key, start)
	require.NoError(t, err)
	require.Equal(t, []conversation.Ticker{wantSchedule}, got)

	short := conversation.TickerCommand{Action: "set", Name: "short", Interval: "3m", ExpiresIn: "1h", Description: "short schedule"}
	result, err := short.Execute(ctx, store, key, start)
	require.NoError(t, err)
	if _, err := provider.DownTo(ctx, 13); err == nil {
		t.Fatal("Down succeeded with an incompatible short timer")
	}
	got, err = store.ListTickers(ctx, key, start)
	require.NoError(t, err)
	require.Equal(t, append([]conversation.Ticker{wantSchedule}, result.Tickers...), got)
	if _, err := store.RemoveTicker(ctx, key, short.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 13); err != nil {
		t.Fatal(err)
	}
	got, err = store.ListTickers(ctx, key, start)
	require.NoError(t, err)
	require.Equal(t, []conversation.Ticker{wantSchedule}, got)
	_, err = provider.Up(ctx)
	require.NoError(t, err)
	wantEvents := []conversation.TickerEvent{
		{ID: 1, Announced: true, Name: "legacy", Description: "existing schedule", ScheduledAt: start.Add(5 * time.Minute)},
		{ID: 2, Name: "legacy", Description: "existing schedule", ScheduledAt: start.Add(10 * time.Minute)},
	}
	if got, err := store.TakeTickerEvents(ctx, key, 8); err != nil || !slices.Equal(got, wantEvents) {
		t.Fatalf("events after migration and rollback = %+v, %v, want %+v", got, err, wantEvents)
	}
}

func TestTickerMigrationIsAdditive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	s := openTestStore(t, path)
	ctx := t.Context()
	key := conversation.Key{ChatID: 100, ThreadID: 3}
	oldMigrations := make(fstest.MapFS)
	for _, name := range []string{"00001_turns.sql", "00002_conversation_contexts.sql", "00004_tool_history.sql"} {
		body, err := fs.ReadFile(migrationFiles, "migrations/"+name)
		require.NoError(t, err)
		oldMigrations[name] = &fstest.MapFile{Data: body}
	}
	old, err := goose.NewProvider(goose.DialectSQLite3, s.conn, oldMigrations)
	require.NoError(t, err)
	if applied, err := old.Up(ctx); err != nil || len(applied) != 0 {
		t.Fatalf("version 4 could not open version 5: %v, %v", applied, err)
	}
	id, err := s.BeginTurn(ctx, key, "legacy user")
	require.NoError(t, err)
	round, err := s.SaveToolRound(ctx, key, id, "", []conversation.ToolCall{{ID: "call", Name: "read_file", Arguments: "{}"}})
	require.NoError(t, err)
	require.NoError(t, s.SaveToolResult(ctx, key, id, round, 0, "legacy result"))
	require.NoError(t, s.FinishTurn(ctx, key, id, "legacy reply"))
	allMigrations, err := fs.Sub(migrationFiles, "migrations")
	require.NoError(t, err)
	current, err := goose.NewProvider(goose.DialectSQLite3, s.conn, allMigrations)
	require.NoError(t, err)
	if _, err := current.DownTo(ctx, 4); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name LIKE 'session_ticker%'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("ticker objects left after Down: %d, %v", count, err)
	}
	turn := readLegacyTurn(t, s, key, id)
	if turn.Assistant != "legacy reply" || len(turn.ToolRounds) != 1 || len(turn.ToolRounds[0].Calls) != 1 ||
		turn.ToolRounds[0].Calls[0].HistoryResult() != "legacy result" {
		t.Fatalf("version 4 history after Down = %+v", turn)
	}
}

func TestPruneGroupTickersRollsBackSchedulesWhenEventDeletionFails(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	key := conversation.Key{ChatID: -1001234567890, ThreadID: 20}
	start := time.Now().Truncate(time.Second)
	cmd := conversation.TickerCommand{Action: "set", Name: "fixture", Description: "check fixture", Interval: "5m", ExpiresIn: "1h"}
	if _, err := cmd.Execute(ctx, store, key, start); err != nil {
		t.Fatal(err)
	}
	if n, err := store.FireTickers(ctx, key.ChatID, start.Add(5*time.Minute), 8); err != nil || n != 1 {
		t.Fatalf("seed event = %d, %v", n, err)
	}
	if _, err := store.conn.ExecContext(ctx, `CREATE TRIGGER stop_prune BEFORE DELETE ON session_ticker_events
		BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	require.Error(t, store.PruneGroupTickers(ctx, nil), "expected prune failure")
	if got, err := store.ListTickers(ctx, key, start); err != nil || len(got) != 1 {
		t.Fatalf("schedule deletion was not rolled back: %v, %v", got, err)
	}
	if pending, err := store.HasPendingTickerEvents(ctx, key); err != nil || !pending {
		t.Fatalf("pending event did not survive rollback: %v, %v", pending, err)
	}
}

func TestTickerTerminalFlagBelongsToEnqueuedSchedule(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	key := conversation.Key{ChatID: -30, ThreadID: 12}
	start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	cmd := conversation.TickerCommand{Action: "set", Name: "check", Interval: "3m", ExpiresIn: "10m", Description: "original"}
	_, err := cmd.Execute(ctx, store, key, start)
	require.NoError(t, err)

	// A bounded poll that runs after expiry still queues the due triggers.
	fired, err := store.FireTickers(ctx, key.ChatID, start.Add(11*time.Minute), 2)
	require.NoError(t, err)
	require.Equal(t, 2, fired)
	fired, err = store.FireTickers(ctx, key.ChatID, start.Add(11*time.Minute), 2)
	require.NoError(t, err)
	require.Equal(t, 1, fired)
	cmd.Description = "replacement"
	_, err = cmd.Execute(ctx, store, key, start.Add(11*time.Minute))
	require.NoError(t, err)
	events, err := store.AnnounceTickerEvents(ctx, key, 8)
	require.NoError(t, err)
	require.Len(t, events, 3)
	for i, event := range events {
		require.Equal(t, "original", event.Description)
		require.Equal(t, start.Add(time.Duration(i+1)*3*time.Minute), event.ScheduledAt)
		require.Equal(t, i == 2, event.Last)
	}
	claimed, err := store.TakeTickerEvents(ctx, key, 8)
	require.NoError(t, err)
	require.Equal(t, events, claimed)
}

func TestTickerPermanentMigration(t *testing.T) {
	ctx := t.Context()
	conn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "history.sqlite3"))
	require.NoError(t, err)
	defer conn.Close()
	migrations, err := fs.Sub(migrationFiles, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	require.NoError(t, err)
	_, err = provider.UpTo(ctx, 18)
	require.NoError(t, err)

	key := conversation.Key{ChatID: -30, ThreadID: 3}
	start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	next, expiry := start.Add(9*time.Minute), start.Add(time.Hour)
	_, err = conn.ExecContext(ctx, `INSERT INTO session_tickers
		(chat_id, thread_id, name, description, interval_ns, expires_at, next_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		key.ChatID, key.ThreadID, "legacy", "old schedule", int64(3*time.Minute), expiry.UnixNano(), next.UnixNano())
	require.NoError(t, err)
	events := []conversation.TickerEvent{
		{ID: 11, Announced: true, Name: "previous", Description: "finished plan", ScheduledAt: start.Add(3 * time.Minute), Last: true},
		{ID: 12, Name: "legacy", Description: "old schedule", ScheduledAt: start.Add(6 * time.Minute)},
	}
	for _, event := range events {
		_, err = conn.ExecContext(ctx, `INSERT INTO session_ticker_events
			(id, chat_id, thread_id, name, description, scheduled_at, announced, last_trigger) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			event.ID, key.ChatID, key.ThreadID, event.Name, event.Description, event.ScheduledAt.UnixNano(), event.Announced, event.Last)
		require.NoError(t, err)
	}

	_, err = provider.UpTo(ctx, 19)
	require.NoError(t, err)
	store := &Store{conn: conn, q: db.New(conn)}
	list, err := store.ListTickers(ctx, key, start)
	require.NoError(t, err)
	require.Equal(t, []conversation.Ticker{{
		Name: "legacy", Description: "old schedule", IntervalMinutes: 3, ExpiresAt: &expiry, NextAt: next,
	}}, list)

	cmd := conversation.TickerCommand{Action: "set", Name: "permanent", Interval: "3m", ExpiresIn: "forever", Description: "weekly report"}
	_, err = cmd.Execute(ctx, store, key, start)
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, 18)
	require.Error(t, err)
	list, err = store.ListTickers(ctx, key, start)
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Nil(t, list[1].ExpiresAt)
	removed, err := store.RemoveTicker(ctx, key, cmd.Name)
	require.NoError(t, err)
	require.True(t, removed)
	_, err = provider.DownTo(ctx, 18)
	require.NoError(t, err)
	gotEvents, err := store.TakeTickerEvents(ctx, key, 8)
	require.NoError(t, err)
	require.Equal(t, events, gotEvents)
}

func TestPermanentTickerRestartAndReplacement(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	key := conversation.Key{ChatID: 19}
	start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	const week = 7 * 24 * time.Hour
	cmd := conversation.TickerCommand{Action: "set", Name: "report", Interval: "7d", ExpiresIn: "90d", Description: "finite"}
	t.Run("replace finite schedule and queue a permanent event", func(t *testing.T) {
		store := openTestStore(t, path)
		_, err := cmd.Execute(ctx, store, key, start)
		require.NoError(t, err)
		fired, err := store.FireTickers(ctx, key.ChatID, start.Add(week), 8)
		require.NoError(t, err)
		require.Equal(t, 1, fired)
		cmd.ExpiresIn, cmd.Description = "forever", "permanent"
		_, err = cmd.Execute(ctx, store, key, start.Add(week))
		require.NoError(t, err)
		fired, err = store.FireTickers(ctx, key.ChatID, start.Add(2*week), 8)
		require.NoError(t, err)
		require.Equal(t, 1, fired)
	})
	t.Run("resume on the original cadence without replaying missed slots", func(t *testing.T) {
		store := openTestStore(t, path)
		restart := start.Add(5*week + time.Hour)
		threads, err := store.ResumeTickers(ctx, key.ChatID, restart, 8)
		require.NoError(t, err)
		require.Equal(t, []int{key.ThreadID}, threads)
		timers, err := store.ListTickers(ctx, key, restart)
		require.NoError(t, err)
		require.Len(t, timers, 1)
		require.Nil(t, timers[0].ExpiresAt)
		due := start.Add(6 * week)
		require.Equal(t, due, timers[0].NextAt)
		pending, err := store.TakeTickerEvents(ctx, key, 8)
		require.NoError(t, err)
		require.Len(t, pending, 2)
		chats, err := store.ActiveTickerChats(ctx, []int64{key.ChatID}, due.Add(-time.Nanosecond))
		require.NoError(t, err)
		require.Empty(t, chats)
		chats, err = store.ActiveTickerChats(ctx, []int64{key.ChatID + 1}, due)
		require.NoError(t, err)
		require.Empty(t, chats)
		chats, err = store.ActiveTickerChats(ctx, []int64{key.ChatID}, due)
		require.NoError(t, err)
		require.Equal(t, []int64{key.ChatID}, chats)
		fired, err := store.FireTickers(ctx, key.ChatID, due.Add(-time.Nanosecond), 8)
		require.NoError(t, err)
		require.Zero(t, fired)
		fired, err = store.FireTickers(ctx, key.ChatID, due, 8)
		require.NoError(t, err)
		require.Equal(t, 1, fired)

		for _, invalid := range []string{"", "invalid", "106752d", "106751d", "6d"} {
			candidate := cmd
			candidate.ExpiresIn = invalid
			_, err := candidate.Execute(ctx, store, key, due)
			require.Error(t, err, "expires_in %q", invalid)
		}
		timers, err = store.ListTickers(ctx, key, due)
		require.NoError(t, err)
		require.Len(t, timers, 1)
		require.Nil(t, timers[0].ExpiresAt)
		require.Equal(t, due.Add(week), timers[0].NextAt)

		cmd.ExpiresIn, cmd.Description = "7d", "finite replacement"
		_, err = cmd.Execute(ctx, store, key, due)
		require.NoError(t, err)
		fired, err = store.FireTickers(ctx, key.ChatID, due.Add(week), 8)
		require.NoError(t, err)
		require.Equal(t, 1, fired)
		timers, err = store.ListTickers(ctx, key, due.Add(week))
		require.NoError(t, err)
		require.Empty(t, timers)

		cmd.ExpiresIn = "forever"
		_, err = cmd.Execute(ctx, store, key, due)
		require.NoError(t, err)
		_, err = (conversation.TickerCommand{Action: "remove", Name: cmd.Name}).Execute(ctx, store, key, due)
		require.NoError(t, err)
		timers, err = store.ListTickers(ctx, key, due)
		require.NoError(t, err)
		require.Empty(t, timers)
		events, err := store.TakeTickerEvents(ctx, key, 8)
		require.NoError(t, err)
		events = append(pending, events...)
		require.Len(t, events, 4)
		for i, at := range []time.Time{start.Add(week), start.Add(2 * week), due, due.Add(week)} {
			require.Equal(t, at, events[i].ScheduledAt)
			require.Equal(t, i == 3, events[i].Last)
		}
		require.Equal(t, "finite", events[0].Description)
		require.Equal(t, "permanent", events[2].Description)
		require.Equal(t, "finite replacement", events[3].Description)
	})
}

func TestTickerAdvanceAtTimestampBounds(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	key := conversation.Key{ChatID: 19}
	const interval = 3 * time.Minute
	first := time.Unix(0, math.MinInt64).UTC()
	last := time.Unix(0, math.MaxInt64).UTC()
	t.Run("recover across more than a signed duration", func(t *testing.T) {
		timer := conversation.Ticker{Name: "permanent", Description: "check report", IntervalMinutes: 3, NextAt: first}
		require.NoError(t, store.SetTicker(ctx, key, timer))
		// Pick a slot near the upper bound using the full unsigned distance.
		slot := last.Add(-time.Duration(uint64(math.MaxUint64) % uint64(interval)))
		now := slot.Add(-time.Nanosecond)
		_, err := store.ResumeTickers(ctx, key.ChatID, now, 8)
		require.NoError(t, err)
		timers, err := store.ListTickers(ctx, key, now)
		require.NoError(t, err)
		require.Len(t, timers, 1)
		require.Equal(t, slot, timers[0].NextAt)
		fired, err := store.FireTickers(ctx, key.ChatID, slot, 8)
		require.ErrorContains(t, err, "outside the supported clock range")
		require.Zero(t, fired)
		events, err := store.TakeTickerEvents(ctx, key, 8)
		require.NoError(t, err)
		require.Empty(t, events)
		removed, err := store.RemoveTicker(ctx, key, timer.Name)
		require.NoError(t, err)
		require.True(t, removed)
	})
	t.Run("fire a finite deadline exactly at the maximum", func(t *testing.T) {
		cmd := conversation.TickerCommand{Action: "set", Name: "finite", Interval: "3m", ExpiresIn: "3m", Description: "check report"}
		_, err := cmd.Execute(ctx, store, key, last.Add(-interval))
		require.NoError(t, err)
		fired, err := store.FireTickers(ctx, key.ChatID, last, 8)
		require.NoError(t, err)
		require.Equal(t, 1, fired)
		events, err := store.TakeTickerEvents(ctx, key, 8)
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.True(t, events[0].Last)
		require.Equal(t, last, events[0].ScheduledAt)
	})
}
