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
	"flashclaw/internal/storage/sqlite/single"
)

func Open(t testing.TB, dir string) (*single.Store, *single.Channels) {
	t.Helper()
	store, err := single.Open(t.Context(), filepath.Join(dir, single.Filename))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return store, single.NewChannels(store, root)
}

func TelegramIdentity(key conversation.Key) single.Identity {
	kind, thread := "private", "root"
	if key.ChatID < 0 {
		kind = "group"
	}
	if key.ThreadID != 0 {
		thread = "topic:" + strconv.Itoa(key.ThreadID)
	}
	return single.Identity{Channel: "telegram", Connector: "bot:101", Principal: "42",
		ChatKind: kind, Chat: strconv.FormatInt(key.ChatID, 10), Thread: thread}
}

func Bind(t testing.TB, channels *single.Channels, identity single.Identity, key conversation.Key) *single.ChannelSession {
	t.Helper()
	session, err := channels.Bind(t.Context(), identity, nil, key, nil, func(_ context.Context, candidate single.Identity) error {
		if candidate != identity {
			return single.ErrNotFound
		}
		return nil
	}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Media.Close()) })
	return session
}
