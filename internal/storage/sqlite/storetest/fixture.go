// Package storetest opens isolated workspace storage for integration fixtures.
package storetest

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/vision"
)

func Open(t testing.TB, dir string, options ...sqlite.ChannelOption) (*sqlite.Store, *sqlite.Channels) {
	t.Helper()
	store, err := OpenDatabase(t.Context(), filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return store, sqlite.NewChannels(store, sqlite.MediaRoots{Images: root}, options...)
}

func TelegramIdentity(key conversation.Key) sqlite.Identity {
	kind, thread := "private", "root"
	if key.ChatID < 0 {
		kind = "group"
	}
	if key.ThreadID != 0 {
		thread = "topic:" + strconv.Itoa(key.ThreadID)
	}
	return sqlite.Identity{Channel: "telegram", Connector: "bot:101", Principal: "42",
		ChatKind: kind, Chat: strconv.FormatInt(key.ChatID, 10), Thread: thread}
}

func Bind(t testing.TB, channels *sqlite.Channels, identity sqlite.Identity, key conversation.Key) *sqlite.ChannelSession {
	t.Helper()
	session, err := channels.Bind(t.Context(), identity, nil, key, nil, func(_ context.Context, candidate sqlite.Identity) error {
		if candidate != identity {
			return sqlite.ErrNotFound
		}
		return nil
	}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session
}

// ModelImage binds a stored fixture image without advertising image tools.
func ModelImage(t testing.TB, ctx context.Context, src io.Reader) (context.Context, []string) {
	t.Helper()
	key := conversation.Key{ChatID: 42}
	_, channels := Open(t, t.TempDir())
	images := Bind(t, channels, TelegramIdentity(key), key).Images
	id, err := images.Put(ctx, src)
	require.NoError(t, err)
	return conversation.WithImageReplayOnly(conversation.WithImageStore(ctx, images)), []string{id}
}

// ReadImage loads the fixture through the same scoped store as a model request.
func ReadImage(t testing.TB, src io.Reader) vision.Image {
	t.Helper()
	ctx, ids := ModelImage(t, t.Context(), src)
	img, err := conversation.ImageStore(ctx).Get(ctx, ids[0])
	require.NoError(t, err)
	return img
}

// RejectIncognitoResetWrites injects deterministic SQLite failures just for
// reset receipts. Call the returned function to restore writes in the same DB.
func RejectIncognitoResetWrites(t testing.TB, dir string) func() {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_incognito_reset BEFORE INSERT ON pending_inputs
		WHEN NEW.incognito_reset=1 BEGIN SELECT RAISE(ABORT, 'test reset write failure'); END`)
	require.NoError(t, err)
	return func() {
		t.Helper()
		_, err := db.ExecContext(t.Context(), `DROP TRIGGER reject_incognito_reset`)
		require.NoError(t, err)
	}
}
