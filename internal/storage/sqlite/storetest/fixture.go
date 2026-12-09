// Package storetest opens isolated workspace storage for integration fixtures.
package storetest

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

func Open(t testing.TB, dir string, options ...sqlite.ChannelOption) (*sqlite.Store, *sqlite.Channels) {
	t.Helper()
	store, err := sqlite.Open(t.Context(), filepath.Join(dir, sqlite.Filename))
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
