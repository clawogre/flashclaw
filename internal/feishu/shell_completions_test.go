package feishu

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/timers"
)

// Each call supplies one deterministic retry signal using the shared runtime's
// pending poll, without waiting for its wall clock or submitting user input.
func pollFeishuShellSource(t *testing.T, ctx context.Context, source timers.Source) {
	t.Helper()
	now := time.Unix(1, 0)
	targets, _, err := source.Discover(ctx, now, 0)
	require.NoError(t, err)
	for _, target := range targets {
		ops, err := target.Open(ctx)
		require.NoError(t, err)
		require.NoError(t, timers.Poll(ctx, ops, now, target.Wake))
	}
}

func seedShellRecoveryMapping(t *testing.T, store *sqlite.Store, chat string, group bool) feishuMapping {
	t.Helper()
	scope := scopeFor(fixtureConfig, incoming{chat: chat, group: group})
	native := resolveFixtureScope(t, store, scope)
	return feishuMapping{Scope: scope, Key: conversation.Key{ThreadID: -int(native.ID())}}
}

func seedPendingFeishuShell(t *testing.T, store *sqlite.Store, mapping feishuMapping, id string) {
	t.Helper()
	seedNamedFeishuShell(t, store, mapping, id, "", 0)
}

func seedNamedFeishuShell(t *testing.T, store *sqlite.Store, mapping feishuMapping, id, name string, exit int) {
	t.Helper()
	ctx := t.Context()
	scope := resolveFixtureScope(t, store, mapping.Scope)
	settings, err := store.Settings(ctx, scope)
	require.NoError(t, err)
	require.NoError(t, store.StartJob(ctx, scope, settings.Generation, id, name))
	require.NoError(t, store.FinishJob(ctx, scope, settings.Generation,
		conversation.ShellJob{ID: id, State: conversation.ShellExited, ExitCode: &exit}))
}

func TestQueuedShellCompletionRechecksGenerationAndAccess(t *testing.T) {
	for _, change := range []string{"reset", "revoked group"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			store, channels := storetest.Open(t, t.TempDir())
			mapping := seedShellRecoveryMapping(t, store, "oc_group", true)
			seedPendingFeishuShell(t, store, mapping, "fixture")
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
				model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
					t.Error("stale completion dispatched inference")
					return "", nil
				}),
				shellPost: func(context.Context, string, string, string) error {
					t.Error("stale completion was posted")
					return nil
				},
			}
			if change == "reset" {
				require.NoError(t, fixtureText(t, store, mapping).ResetContext(ctx, mapping.Key))
			} else {
				b.cfg.GroupChatIDs = nil
			}
			b.shellCompletionTurn(ctx, mapping)
			assert.Empty(t, handoffFixtureTurns(t, store, mapping))
		})
	}
}

func TestRecoverPersistedShellCompletion(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, _, closeStore := openTestStore(t, dir)
	mapping := seedShellRecoveryMapping(t, store, "oc_private", false)
	seedPendingFeishuShell(t, store, mapping, "completed")
	foreignScope := mapping.Scope
	foreignScope.UserOpenID = "ou_other"
	foreignNative := resolveFixtureScope(t, store, foreignScope)
	foreign := feishuMapping{Key: conversation.Key{ThreadID: -int(foreignNative.ID())}, Scope: foreignScope}
	seedPendingFeishuShell(t, store, foreign, "foreign")
	closeStore()

	store, channels, closeStore := openTestStore(t, dir)
	defer closeStore()
	var posts []string
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
		model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			if assert.Len(t, messages, 1) {
				assert.Contains(t, messages[0].Content, `"id":"completed"`)
			}
			return "fixture reply", nil
		}),
		shellPost: func(_ context.Context, chat, key, _ string) error {
			assert.Equal(t, mapping.Scope.ChatID, chat)
			posts = append(posts, key)
			return nil
		},
	}
	var offered []feishuMapping
	source := b.scopedTickerSource(nil, func(ctx context.Context, wake feishuMapping) bool {
		offered = append(offered, wake)
		if len(offered) == 1 {
			return false // The lane is temporarily unavailable.
		}
		b.shellCompletionTurn(ctx, wake)
		return true
	})
	for range 3 {
		pollFeishuShellSource(t, ctx, source)
	}
	assert.Equal(t, []feishuMapping{mapping, mapping}, offered)
	assert.Equal(t, []string{"shell_completion\x00completed"}, posts)
	unclaimed, err := store.PendingJobExits(ctx, resolveFixtureScope(t, store, foreign.Scope), 0, 1)
	require.NoError(t, err)
	require.Len(t, unclaimed, 1)
	assert.Equal(t, "foreign", unclaimed[0].ID)
}
