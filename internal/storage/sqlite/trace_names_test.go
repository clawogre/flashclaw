package sqlite

import (
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestTraceNameMigrationKeepsVersion7State(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	s := openTestStore(t, path)
	all, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	current, err := goose.NewProvider(goose.DialectSQLite3, s.conn, all)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := current.DownTo(ctx, 7); err != nil {
		t.Fatal(err)
	}
	k := conversation.Key{ChatID: -20, ThreadID: 2}
	id, err := s.BeginTurn(ctx, k, "existing history")
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now()
	cmd := conversation.TickerCommand{Action: "set", Name: "keep", Interval: "5m", ExpiresIn: "1h", Description: "existing timer"}
	if _, err := cmd.Execute(ctx, s, k, when); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, path)
	if err := s.SaveTelegramGroupTraceName(ctx, k.ChatID, "Example group"); err != nil {
		t.Fatal(err)
	}
	if name, err := s.TelegramGroupTraceName(ctx, k.ChatID); err != nil || name != "Example group" {
		t.Fatalf("new name = %q, %v", name, err)
	}
	entries, err := fs.ReadDir(all, ".")
	if err != nil {
		t.Fatal(err)
	}
	oldFiles := make(fstest.MapFS)
	for _, e := range entries {
		if e.Name() >= "00008_telegram_trace_names.sql" {
			continue
		}
		body, err := fs.ReadFile(all, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		oldFiles[e.Name()] = &fstest.MapFile{Data: body}
	}
	old, err := goose.NewProvider(goose.DialectSQLite3, s.conn, oldFiles)
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := old.Up(ctx); err != nil || len(applied) != 0 {
		t.Fatalf("version 7 could not reopen version 8: %v, %v", applied, err)
	}
	if rows, err := s.OldestTurns(ctx, k, 0, id, 1); err != nil || len(rows) != 1 || rows[0].User != "existing history" {
		t.Fatalf("old history changed: %v, %v", rows, err)
	}
	if timers, err := s.ListTickers(ctx, k, when); err != nil || len(timers) != 1 || timers[0].Name != "keep" {
		t.Fatalf("old timers changed: %v, %v", timers, err)
	}
}
