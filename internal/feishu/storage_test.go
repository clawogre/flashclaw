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
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/storage/sqlite/single/storetest"
)

func testChannels(t testing.TB) *single.Channels {
	t.Helper()
	_, channels := storetest.Open(t, t.TempDir())
	return channels
}

func openTestStore(t testing.TB, dir string) (*single.Store, *single.Channels, func()) {
	t.Helper()
	store, err := single.Open(t.Context(), filepath.Join(dir, single.Filename))
	require.NoError(t, err)
	closeStore := sync.OnceFunc(func() { require.NoError(t, store.Close()) })
	t.Cleanup(closeStore)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	closeRoot := sync.OnceFunc(func() { require.NoError(t, root.Close()) })
	t.Cleanup(closeRoot)
	return store, single.NewChannels(store, root), func() { closeRoot(); closeStore() }
}

func bindFeishuFixture(t testing.TB, channels *single.Channels, scope feishuScope) *single.ChannelSession {
	t.Helper()
	return storetest.Bind(t, channels, feishuIdentity(scope), conversation.Key{})
}

func storedFeishuScopes(t testing.TB, store *single.Store, cfg config.Feishu) []single.ScopedIdentity {
	t.Helper()
	scopes, _, err := store.AuthorizedPage(t.Context(), "feishu", cfg.AppID, cfg.UserOpenID, 0, 100,
		allowFixtureIdentity)
	require.NoError(t, err)
	return scopes
}

func resolveFixtureScope(t testing.TB, store *single.Store, scope feishuScope) single.Scope {
	t.Helper()
	native, err := store.Resolve(t.Context(), feishuIdentity(scope), nil, allowFixtureIdentity)
	require.NoError(t, err)
	return native
}

func allowFixtureIdentity(context.Context, single.Identity) error { return nil }

func fixtureText(t testing.TB, store *single.Store, mapping feishuMapping) *single.TextHistory {
	t.Helper()
	history, err := store.BindTextHistory(t.Context(), feishuIdentity(mapping.Scope), nil, mapping.Key, allowFixtureIdentity, false)
	require.NoError(t, err)
	return history
}
