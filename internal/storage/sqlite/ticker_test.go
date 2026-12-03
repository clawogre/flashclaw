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
		now                  time.Time
		valid                bool
	}{
		{"exact limits", "3m", "30d", start, true},
		{"exact final deadline", "30d", "30d", start, true},
		{"below minimum", "2m", "30d", start, false},
		{"expired before first slot", "1h", "59m", start, false},
		{"overflowing input", "99999999999999999999d", "30d", start, false},
		{"five digit duration out of range", "5m", "99999d", start, false},
		{"unrepresentable deadline", "5m", "5m", time.Unix(0, math.MaxInt64).Add(-time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := conversation.TickerCommand{Action: "set", Name: "bounds", Interval: tc.interval, ExpiresIn: tc.life, Description: "check time bounds"}
			got, err := cmd.Execute(t.Context(), store, key, tc.now)
			if (err == nil) != tc.valid {
				t.Fatalf("set = %+v, %v", got, err)
			}
			if tc.valid && (len(got.Tickers) != 1 || got.Tickers[0].NextAt.Sub(start) < 3*time.Minute || got.Tickers[0].ExpiresAt.Sub(start) != 30*24*time.Hour) {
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
	wantSchedule := conversation.Ticker{
		Name: "legacy", Description: "existing schedule", IntervalMinutes: 5,
		ExpiresAt: start.Add(time.Hour), NextAt: start.Add(15 * time.Minute),
	}
	if _, err := provider.UpTo(ctx, 14); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ListTickers(ctx, key, start); err != nil || !slices.Equal(got, []conversation.Ticker{wantSchedule}) {
		t.Fatalf("schedule after Up = %+v, %v", got, err)
	}

	short := conversation.TickerCommand{Action: "set", Name: "short", Interval: "3m", ExpiresIn: "1h", Description: "short schedule"}
	result, err := short.Execute(ctx, store, key, start)
	require.NoError(t, err)
	if _, err := provider.DownTo(ctx, 13); err == nil {
		t.Fatal("Down succeeded with an incompatible short timer")
	}
	if got, err := store.ListTickers(ctx, key, start); err != nil || !slices.Equal(got, append([]conversation.Ticker{wantSchedule}, result.Tickers...)) {
		t.Fatalf("schedules after failed Down = %+v, %v", got, err)
	}
	if _, err := store.RemoveTicker(ctx, key, short.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 13); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ListTickers(ctx, key, start); err != nil || !slices.Equal(got, []conversation.Ticker{wantSchedule}) {
		t.Fatalf("schedule after Down = %+v, %v", got, err)
	}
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
