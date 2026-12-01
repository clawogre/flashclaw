package sqlite

import (
	"io/fs"
	"path/filepath"
	"reflect"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func TestMemoryEpochBoundaries(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "db", "history.sqlite3")
	s := openTestStore(t, path)
	key := conversation.Key{ChatID: -2, ThreadID: 8}
	begin := func(k conversation.Key, text string) int64 {
		t.Helper()
		id, err := s.BeginTurn(ctx, k, text)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	finish := func(id int64) {
		t.Helper()
		if err := s.FinishTurn(ctx, key, id, "done"); err != nil {
			t.Fatal(err)
		}
	}
	old := begin(key, "pre-feature history")
	finish(old)
	var events []int64
	if err := s.EnableEpochs(ctx, func(id int64) { events = append(events, id) }); err != nil {
		t.Fatal(err)
	}
	a, err := s.BeginTurnWithReplyTarget(ctx, key, "second option", "1. A\n2. B")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatal("in-flight turn was published")
	}
	finish(a)
	n1 := events[0]
	_ = begin(conversation.Key{ChatID: -2, ThreadID: 9}, "another topic")
	b := begin(key, "retain as context")
	finish(b)
	if !reflect.DeepEqual(events, []int64{n1, n1}) {
		t.Fatalf("events=%v", events)
	}
	reader, err := OpenEpochReader(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	load := func(id int64) conversation.Epoch {
		t.Helper()
		e, err := reader.Epoch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	snap := load(n1)
	if snap.OwnedAfterID != old || snap.MemoryVersion != old || snap.CurrentVersion != b {
		t.Fatalf("bad baseline: %+v", snap)
	}
	c := begin(key, "pending input that triggered auto compaction")
	state, err := s.LoadContext(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	state.LastID = c - 1
	if ok, err := s.SaveCompaction(ctx, key, state, a, "summary through A"); err != nil || !ok {
		t.Fatalf("compact: %v %v", ok, err)
	}
	if events[len(events)-1] != n1 {
		t.Fatal("sealed epoch not published")
	}
	if err := s.FinalizeUnfinishedEpochTurn(ctx, key, c); err != nil {
		t.Fatal(err)
	}
	n2 := events[len(events)-1]
	if n1 == n2 || load(n1) != snap {
		t.Fatalf("sealed snapshot changed: %+v %+v", snap, load(n1))
	}
	if err := s.AdvanceEpochMemory(ctx, n1, a); err != nil {
		t.Fatal(err)
	}
	if got := load(n1); got.MemoryVersion != a || got.CurrentVersion != b {
		t.Fatalf("advance crossed captured version: %+v", got)
	}
	read := func(e conversation.Epoch) []conversation.StoredTurn {
		t.Helper()
		rows, err := reader.EpochTurns(ctx, e, 0, 16)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if rows := read(snap); len(rows) != 3 || rows[1].ID != a || rows[1].MemoryReplyTarget != "1. A\n2. B" {
		t.Fatalf("old rows: %+v", rows)
	}
	latest := load(n2)
	if latest.BaseThroughID != a || latest.OwnedAfterID != b || latest.MemoryVersion != b || latest.CurrentVersion != c {
		t.Fatalf("bad inherited baseline: %+v", latest)
	}
	if rows := read(latest); len(rows) != 2 || rows[0].ID != b || rows[1].ID != c || rows[1].Assistant != "" {
		t.Fatalf("new rows: %+v", rows)
	}
	if err := s.ResetContext(ctx, key); err != nil {
		t.Fatal(err)
	}
	if events[len(events)-1] != n2 || load(n2) != latest {
		t.Fatal("renew lost old epoch")
	}
	d := begin(key, "fresh")
	finish(d)
	n3 := load(events[len(events)-1])
	if n3.ID == n2 || n3.Summary != "" || n3.BaseThroughID != c {
		t.Fatalf("bad renewed epoch: %+v", n3)
	}
	if rows := read(n3); len(rows) != 1 || rows[0].ID != d {
		t.Fatalf("renewed rows: %+v", rows)
	}
}

func TestMemoryEpochRecoversUnfinishedAfterReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "db", "history.sqlite3")
	key := conversation.Key{ChatID: 1}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnableEpochs(ctx, func(int64) { t.Fatal("unexpected notice") }); err != nil {
		t.Fatal(err)
	}
	turn, err := s.BeginTurn(ctx, key, "remember this")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var id int64
	if err := s.EnableEpochs(ctx, func(got int64) { id = got }); err != nil {
		t.Fatal(err)
	}
	e, err := s.Epoch(ctx, id)
	if err != nil || e.CurrentVersion != turn || e.MemoryVersion != 0 {
		t.Fatalf("recovery: %+v, %v", e, err)
	}
	if err := s.DisableEpochs(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.q.ActiveEpoch(ctx, db.ActiveEpochParams{ChatID: 1}); err == nil {
		t.Fatal("disabled epoch is still active")
	}
}

func TestMemoryEpochMigrationKeepsVersion8History(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "db", "history.sqlite3")
	s := openTestStore(t, path)
	files, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, s.conn, files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 8); err != nil {
		t.Fatal(err)
	}
	key := conversation.Key{ChatID: -50, ThreadID: 2}
	old, err := s.BeginTurn(ctx, key, "pre-upgrade input")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTurn(ctx, key, old, "pre-upgrade reply"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTelegramGroupTraceName(ctx, key.ChatID, "pre-upgrade group"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, path)
	var noticed int64
	if err := s.EnableEpochs(ctx, func(id int64) { noticed = id }); err != nil {
		t.Fatal(err)
	}
	if noticed != 0 {
		t.Fatal("upgrade automatically enqueued old history")
	}
	id, err := s.BeginTurn(ctx, key, "post-upgrade input")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTurn(ctx, key, id, "post-upgrade reply"); err != nil {
		t.Fatal(err)
	}
	e, err := s.Epoch(ctx, noticed)
	if err != nil || e.OwnedAfterID != old || e.MemoryVersion != old || e.CurrentVersion != id {
		t.Fatalf("bad migration baseline: %+v %v", e, err)
	}
	name, err := s.TelegramGroupTraceName(ctx, key.ChatID)
	if err != nil || name != "pre-upgrade group" {
		t.Fatalf("lost group name: %q %v", name, err)
	}
	rows, err := s.EpochTurns(ctx, e, 0, 16)
	if err != nil || len(rows) != 2 || rows[0].Assistant != "pre-upgrade reply" {
		t.Fatalf("lost history: %+v %v", rows, err)
	}
	oldFiles := fstest.MapFS{}
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() >= "00009_context_epochs.sql" {
			continue
		}
		body, err := fs.ReadFile(files, entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		oldFiles[entry.Name()] = &fstest.MapFile{Data: body}
	}
	previous, err := goose.NewProvider(goose.DialectSQLite3, s.conn, oldFiles)
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := previous.Up(ctx); err != nil || len(applied) != 0 {
		t.Fatalf("version 8 migration set could not reopen version 9: %v, %v", applied, err)
	}
}
