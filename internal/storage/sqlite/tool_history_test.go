package sqlite

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestToolHistoryMigrationAfterRevertedVersionThree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	key := conversation.Key{ChatID: -20, ThreadID: 1}
	t.Run("version three database", func(t *testing.T) {
		if err := privateFiles(path); err != nil {
			t.Fatal(err)
		}
		conn, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		migrations := fstest.MapFS{
			"00003_background_tasks.sql": {Data: []byte(`-- +goose Up
CREATE TABLE background_tasks (id INTEGER PRIMARY KEY, description TEXT NOT NULL);
INSERT INTO background_tasks VALUES (1, 'legacy row');
`)},
		}
		for _, name := range []string{"00001_turns.sql", "00002_conversation_contexts.sql"} {
			data, err := fs.ReadFile(migrationFiles, "migrations/"+name)
			if err != nil {
				t.Fatal(err)
			}
			migrations[name] = &fstest.MapFile{Data: data}
		}
		provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := provider.Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(t.Context(),
			"INSERT INTO turns (chat_id, thread_id, user_text, assistant_text) VALUES (?, ?, 'old input', 'old answer')",
			key.ChatID, key.ThreadID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("upgrade and reopen", func(t *testing.T) {
		s := openTestStore(t, path)
		checkNewestTurns(t, s, key, 2, conversation.Turn{User: "old input", Assistant: "old answer"})
		var before string
		if err := s.conn.QueryRowContext(t.Context(), "SELECT description FROM background_tasks WHERE id = 1").Scan(&before); err != nil || before != "legacy row" {
			t.Fatalf("reverted migration data changed: %v", err)
		}
		var count int
		if err := s.conn.QueryRowContext(t.Context(),
			"SELECT COUNT(*) FROM goose_db_version WHERE version_id IN (3, 4) AND is_applied").Scan(&count); err != nil || count != 2 {
			t.Fatalf("migration entries = %d, error = %v", count, err)
		}
		turnID, err := s.BeginTurn(t.Context(), key, "new input")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SaveToolRound(t.Context(), key, turnID, "", []conversation.ToolCall{{ID: "new", Name: "read_file", Arguments: "{}"}}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("new history survives another reopen", func(t *testing.T) {
		s := openTestStore(t, path)
		rows, err := s.NewestTurns(t.Context(), key, 0, 99, 2)
		if err != nil || len(rows) != 2 || len(rows[0].ToolRounds) != 1 || rows[0].ToolRounds[0].Calls[0].Result != nil || len(rows[1].ToolRounds) != 0 {
			t.Fatalf("wrong history after upgrade: %v", err)
		}
	})
}

func TestToolHistoryWritesAreAtomicAndScoped(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	ctx := t.Context()
	first := conversation.Key{ChatID: -20, ThreadID: 1}
	other := conversation.Key{ChatID: first.ChatID, ThreadID: 2}
	const input = "多字节\x00输入"
	id, err := s.BeginTurn(ctx, first, input)
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := s.BeginTurn(ctx, other, "other topic")
	if err != nil {
		t.Fatal(err)
	}
	calls := []conversation.ToolCall{{ID: "one", Name: "read_file", Arguments: "{ }"}, {ID: "two", Name: "read_file", Arguments: "{}"}}
	if _, err := s.SaveToolRound(ctx, other, id, "", calls); err == nil {
		t.Fatal("another topic inserted a tool round")
	}
	if _, err := s.conn.ExecContext(ctx, `
CREATE TRIGGER fail_tool_call BEFORE INSERT ON tool_calls WHEN NEW.position = 1 BEGIN
    SELECT RAISE(ABORT, 'fixture failed');
END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveToolRound(ctx, first, id, "", calls); err == nil {
		t.Fatal("expected a failed tool round insert")
	}
	var count int
	if err := s.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM tool_rounds").Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial batch left %d rounds, error = %v", count, err)
	}
	if _, err := s.conn.ExecContext(ctx, "DROP TRIGGER fail_tool_call"); err != nil {
		t.Fatal(err)
	}
	roundID, err := s.SaveToolRound(ctx, first, id, "checking", calls)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveToolResult(ctx, other, otherID, roundID, 0, "wrong turn"); err == nil {
		t.Fatal("another turn wrote a result")
	}
	if err := s.SaveToolResult(ctx, first, id, roundID, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveToolResult(ctx, first, id, roundID, 0, "overwrite"); err == nil {
		t.Fatal("a second write overwrote the result")
	}
	if err := s.AddTurnInputs(ctx, first, id, "🍂 supplement"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveToolRound(ctx, first, id, "", calls[:1]); err != nil {
		t.Fatal(err)
	}
	turns, err := s.OldestTurns(ctx, first, 0, otherID, 2)
	if err != nil || len(turns) != 1 || len(turns[0].ToolRounds) != 2 {
		t.Fatalf("tool rounds = %+v, error = %v", turns, err)
	}
	rounds := turns[0].ToolRounds
	if rounds[0].InputBytes != len(input) || rounds[1].InputBytes != len(input+"\n\n🍂 supplement") ||
		rounds[0].Text != "checking" || len(rounds[0].Calls) != 2 || rounds[0].Calls[0].ToolCall != calls[0] ||
		rounds[0].Calls[0].Result == nil || *rounds[0].Calls[0].Result != "" || rounds[0].Calls[1].Result != nil {
		t.Fatal("the archive lost the input boundary, call order, or empty result")
	}
}

func TestToolHistoryRejectsCorruptOffsets(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	ctx := t.Context()
	key := conversation.Key{ChatID: -20, ThreadID: 1}
	const initial = "雪山"
	const followUp = "next\n\n"
	const end = len(initial + "\n\n" + followUp)
	id, err := s.BeginTurn(ctx, key, initial)
	if err != nil {
		t.Fatal(err)
	}
	calls := []conversation.ToolCall{{ID: "one", Name: "read_file", Arguments: "{}"}}
	firstRound, err := s.SaveToolRound(ctx, key, id, "", calls)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTurnInputs(ctx, key, id, followUp); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveToolRound(ctx, key, id, "", calls); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		first, second int
	}{
		{"zero", 0, end},
		{"past the input", len(initial), end + 1},
		{"one trailing byte", len(initial), end - 1},
		{"two trailing bytes", len(initial), end - 2},
		{"inside a rune", 1, end},
		{"missing separator", len("雪"), end},
		{"decreasing offsets", end, len(initial)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.conn.ExecContext(t.Context(),
				"UPDATE tool_rounds SET input_bytes = CASE WHEN id = ? THEN ? ELSE ? END WHERE turn_id = ?",
				firstRound, tc.first, tc.second, id); err != nil {
				t.Fatal(err)
			}
			rows, err := s.OldestTurns(t.Context(), key, 0, id, 1)
			if err == nil || len(rows) != 0 {
				t.Fatal("history should reject the invalid offset before rendering it")
			}
		})
	}
}
