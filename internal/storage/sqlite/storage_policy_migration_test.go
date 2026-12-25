package sqlite

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/vision"
)

func TestStoragePolicyMigrationKeepsDataAndIntegrity(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	writer, _, err := openWriter(path, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	entries, err := workspaceMigrations.ReadDir("migrations")
	require.NoError(t, err)
	prior := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() == "00015_storage_policy_constraints.sql" {
			break
		}
		name := "migrations/" + entry.Name()
		data, err := workspaceMigrations.ReadFile(name)
		require.NoError(t, err)
		prior[name] = &fstest.MapFile{Data: data}
	}
	require.Len(t, prior, 14)
	require.NoError(t, prepareSchema(ctx, writer, prior, path, true))

	identity := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", Chat: "3", ChatKind: "private", Thread: "root"}
	imageID, digest := strings.Repeat("a", 40)+".png", strings.Repeat("a", 64)
	_, err = writer.ExecContext(ctx, `
		INSERT INTO channel_chats(id,channel,connector_key,principal_key,external_chat_key,chat_kind) VALUES (1,'telegram','bot:1','2','3','private');
		INSERT INTO conversations(id,chat_id,external_thread_key) VALUES (1,1,'root');`)
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, `INSERT INTO images(conversation_id,image_id,digest,format,size_bytes,width,height,original_digest,original_format,original_size_bytes,original_width,original_height)
		VALUES (1,?,?,'png',123,4,5,?,'png',456,8,9)`, imageID, digest, digest)
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, `INSERT INTO inbound_media(conversation_id,external_message_key,part_no,bundle_key,bundle_order,media_kind,image_id,caption)
		VALUES (1,'source',0,'bundle',0,'image',?,'retained caption')`, imageID)
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, `INSERT INTO shell_jobs(job_id,conversation_id,generation,name,state,exit_code,stdout,stderr,completion_pending,origin_turn_id)
		VALUES ('shell-fixture',1,0,'fixture','exited',0,X'6F7574',X'657272',1,42)`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	store, err := OpenExisting(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	assertRetained := func() {
		var caption, stdout, stderr string
		var original, pending, origin int
		require.NoError(t, store.db.QueryRowContext(ctx, `SELECT m.caption,i.original_size_bytes FROM inbound_media m
			JOIN images i ON i.conversation_id=m.conversation_id AND i.image_id=m.image_id WHERE m.external_message_key='source'`).Scan(&caption, &original))
		require.Equal(t, "retained caption", caption)
		require.Equal(t, 456, original)
		require.NoError(t, store.db.QueryRowContext(ctx, `SELECT stdout,stderr,completion_pending,origin_turn_id FROM shell_jobs WHERE job_id='shell-fixture'`).Scan(&stdout, &stderr, &pending, &origin))
		require.Equal(t, "out", stdout)
		require.Equal(t, "err", stderr)
		require.Equal(t, 1, pending)
		require.Equal(t, 42, origin)
		rows, err := store.db.QueryContext(ctx, `PRAGMA foreign_key_check`)
		require.NoError(t, err)
		defer rows.Close()
		require.False(t, rows.Next())
		require.NoError(t, rows.Err())
	}
	assertRetained()
	scope, err := store.Lookup(ctx, identity, allowFixture)
	require.NoError(t, err)
	catalog := imageCatalog{store: store, scope: scope}
	excess := vision.ContentRecord{Metadata: vision.Metadata{SHA1: strings.Repeat("b", 40), Suffix: ".png", Size: vision.MaxStoredBytes + 1, Width: 4, Height: 5}, Digest: digest}
	require.ErrorIs(t, catalog.RegisterContent(ctx, excess), vision.ErrImageMismatch)
	_, err = store.db.ExecContext(ctx, `UPDATE images SET size_bytes=5000001,width=9000,height=9000 WHERE image_id=?`, imageID)
	require.NoError(t, err, "SQL no longer owns the current image normalization limits")
	_, err = catalog.LookupContent(ctx, imageID)
	require.ErrorIs(t, err, vision.ErrImageMismatch, "lookup must not load an unchecked image")
	_, err = store.db.ExecContext(ctx, `UPDATE images SET width=0 WHERE image_id=?`, imageID)
	require.ErrorContains(t, err, "CHECK constraint failed")
	_, err = store.db.ExecContext(ctx, `UPDATE inbound_media SET image_id='missing' WHERE external_message_key='source'`)
	require.ErrorContains(t, err, "FOREIGN KEY constraint failed")
	_, err = store.db.ExecContext(ctx, `UPDATE shell_jobs SET stdout=zeroblob(16385),stderr=zeroblob(16385) WHERE job_id='shell-fixture'`)
	require.NoError(t, err, "SQL no longer owns the current output capture limit")
	_, err = store.db.ExecContext(ctx, `UPDATE shell_jobs SET exit_code=NULL WHERE job_id='shell-fixture'`)
	require.ErrorContains(t, err, "CHECK constraint failed")
	require.NoError(t, store.StartJob(ctx, scope, 0, "shell-new", "new fixture"))
	job := conversation.ShellJob{ID: "shell-new", State: conversation.ShellExited, ExitCode: new(0),
		ShellJobOutput: conversation.ShellJobOutput{Stdout: strings.Repeat("a", conversation.MaxShellOutputBytes+1)}}
	require.ErrorContains(t, store.FinishJob(ctx, scope, 0, job), "output exceeds per-stream byte limit")

	migrations, err := fs.Sub(workspaceMigrations, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, store.db, migrations, goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err)
	_, err = provider.Down(ctx)
	require.ErrorContains(t, err, "CHECK constraint failed", "downgrade refuses incompatible data rather than clipping it")
	_, err = store.db.ExecContext(ctx, `UPDATE images SET size_bytes=123,width=4,height=5; UPDATE shell_jobs SET stdout=X'6F7574',stderr=X'657272' WHERE job_id='shell-fixture'`)
	require.NoError(t, err)
	_, err = provider.Down(ctx)
	require.NoError(t, err)
	require.NoError(t, prepareSchema(ctx, store.db, prior, path, false))
	assertRetained()
}
