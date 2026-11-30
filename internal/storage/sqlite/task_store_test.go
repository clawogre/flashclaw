package sqlite

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
)

func TestTaskMigrationPreservesLegacyConversation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	key := conversation.Key{ChatID: -100123, ThreadID: 42}
	t.Run("seed database at version two", func(t *testing.T) {
		if err := privateFiles(path); err != nil {
			t.Fatal(err)
		}
		conn, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		migrations, err := fs.Sub(migrationFiles, "migrations")
		if err != nil {
			t.Fatal(err)
		}
		provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := provider.UpTo(t.Context(), 2); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(t.Context(), `
			INSERT INTO turns(chat_id, thread_id, user_text, assistant_text)
			VALUES (?, ?, 'old archived user', 'old archived assistant'),
			       (?, ?, 'legacy active user', 'legacy active assistant'),
			       (?, ?, 'legacy unfinished input', '')
		`, key.ChatID, key.ThreadID, key.ChatID, key.ThreadID, key.ChatID, key.ThreadID); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(t.Context(), `
			INSERT INTO conversation_contexts(chat_id, thread_id, through_id, summary)
			VALUES (?, ?, 1, 'legacy conversation summary')
		`, key.ChatID, key.ThreadID); err != nil {
			t.Fatal(err)
		}
	})

	store := openTestStore(t, path)
	scope := tasks.Scope{Owner: tasks.Owner{ChatID: key.ChatID, UserID: 700}, ThreadID: key.ThreadID}
	id, err := store.InsertTask(t.Context(), tasks.Launch{Scope: scope, MessageID: 100}, "独立任务")
	if err != nil || id <= 0 {
		t.Fatalf("task insert after migration = %d, %v", id, err)
	}
	model := turnTestModel(func(_ context.Context, messages []conversation.Message) (string, error) {
		if len(messages) != 5 || !strings.Contains(messages[0].Content, "legacy conversation summary") ||
			messages[1].Content != "legacy active user" || messages[2].Content != "legacy active assistant" ||
			!strings.Contains(messages[3].Content, "legacy unfinished input") || messages[4].Content != "new input" {
			t.Errorf("conversation after migration = %+v", messages)
		}
		return "new assistant reply", nil
	})
	reply, err := conversation.New(model, store, key).Reply(t.Context(), "new input")
	if err != nil || reply != "new assistant reply" {
		t.Fatalf("conversation reply after migration = %q, %v", reply, err)
	}
	checkNewestTurns(t, store, key, 3,
		conversation.Turn{User: "new input", Assistant: "new assistant reply"},
		conversation.Turn{User: "legacy unfinished input"},
		conversation.Turn{User: "legacy active user", Assistant: "legacy active assistant"},
	)
	archived, err := store.OldestTurns(t.Context(), key, 0, 1, 1)
	if err != nil || len(archived) != 1 || archived[0].User != "old archived user" || archived[0].Assistant != "old archived assistant" {
		t.Fatalf("archived conversation after migration = %+v, %v", archived, err)
	}
}
