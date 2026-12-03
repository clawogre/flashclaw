package sqlite

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func TestTelegramMediaKindsMigrationPreservesLegacyGroups(t *testing.T) {
	ctx := t.Context()
	conn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "history.sqlite3"))
	require.NoError(t, err)
	defer conn.Close()
	migrations, err := fs.Sub(migrationFiles, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	require.NoError(t, err)
	if _, err := provider.UpTo(ctx, 12); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []string{"photo", "document"} {
		if _, err := conn.ExecContext(ctx, "INSERT INTO telegram_media_groups VALUES (-10, 42, ?, 7, ?)", kind, kind); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO telegram_media_group_members VALUES (-10, 42, ?, ?, ?)", kind, i+20, kind+"-reference"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := provider.UpTo(ctx, 13); err != nil {
		t.Fatal(err)
	}
	store := &Store{conn: conn, q: db.New(conn)}
	key := conversation.Key{ChatID: -10, ThreadID: 42}
	for i, kind := range []string{"photo", "document"} {
		group, err := store.LoadTelegramMediaGroup(ctx, key, 7, "", i+20)
		if err != nil || group.ID != kind || group.Kind != kind || len(group.Members) != 1 ||
			group.Members[0] != (conversation.MediaGroupMember{MessageID: i + 20, Reference: kind + "-reference"}) {
			t.Fatalf("legacy %s group changed during migration: %+v, %v", kind, group, err)
		}
	}
}
