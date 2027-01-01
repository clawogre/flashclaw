package feishu

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

func testChannels(t testing.TB) *sqlite.Channels {
	t.Helper()
	_, channels := storetest.Open(t, t.TempDir())
	return channels
}

func openTestStore(t testing.TB, dir string) (*sqlite.Store, *sqlite.Channels, func()) {
	t.Helper()
	store, err := storetest.OpenDatabase(t.Context(), filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	closeStore := sync.OnceFunc(func() { require.NoError(t, store.Close()) })
	t.Cleanup(closeStore)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	closeRoot := sync.OnceFunc(func() { require.NoError(t, root.Close()) })
	t.Cleanup(closeRoot)
	return store, sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root}), func() { closeRoot(); closeStore() }
}

func bindFeishuFixture(t testing.TB, channels *sqlite.Channels, scope feishuScope) *sqlite.ChannelSession {
	t.Helper()
	return storetest.Bind(t, channels, feishuIdentity(scope), conversation.Key{})
}

func storedFeishuScopes(t testing.TB, store *sqlite.Store, cfg config.Feishu) []sqlite.ScopedIdentity {
	t.Helper()
	scopes, _, err := store.AuthorizedPage(t.Context(), "feishu", cfg.AppID, cfg.UserOpenID, 0, 100,
		allowFixtureIdentity)
	require.NoError(t, err)
	return scopes
}

func resolveFixtureScope(t testing.TB, store *sqlite.Store, scope feishuScope) sqlite.Scope {
	t.Helper()
	native, err := store.Resolve(t.Context(), feishuIdentity(scope), nil, allowFixtureIdentity)
	require.NoError(t, err)
	return native
}

func allowFixtureIdentity(context.Context, sqlite.Identity) error { return nil }

func fixtureText(t testing.TB, store *sqlite.Store, mapping feishuMapping) *sqlite.TextHistory {
	t.Helper()
	history, err := store.BindTextHistory(t.Context(), feishuIdentity(mapping.Scope), nil, mapping.Key, allowFixtureIdentity, false)
	require.NoError(t, err)
	return history
}
