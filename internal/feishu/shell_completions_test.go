package feishu

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
)

func TestRecoverPersistedShellCompletion(t *testing.T) {
	for _, mode := range []string{"restart with unavailable queue", "worker canceled before claim"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "history.sqlite3")
			writer, err := sqlite.Open(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, writer.Close()) })

			original := seedShellRecoveryMapping(t, writer, "oc_group", true)
			revoked := seedShellRecoveryMapping(t, writer, "oc_revoked", true)
			foreignScope := original.Scope
			foreignScope.UserOpenID = "ou_foreign"
			foreignKey, err := writer.ResolveFeishuKey(ctx, foreignScope)
			require.NoError(t, err)
			seedPendingFeishuShell(t, writer, original.Key, "original")
			seedPendingFeishuShell(t, writer, revoked.Key, "revoked")
			seedPendingFeishuShell(t, writer, foreignKey, "foreign")

			if mode == "restart with unavailable queue" {
				require.NoError(t, writer.Close())
				reopened, err := sqlite.Open(ctx, path)
				require.NoError(t, err)
				writer = reopened
			}
			// A running job started in the current process survives worker replacement.
			scope := conversation.ShellJobScope{Key: original.Key}
			seedShellRecoveryJob(t, writer, scope, "live")
			h := NewHistory(writer, fixtureConfig, nil)
			var q *inbox
			var offered []sqlite.FeishuMapping
			var accepted []bool
			source := h.shellCompletionSource(func(ctx context.Context, mapping sqlite.FeishuMapping) bool {
				ok := q != nil && q.tryAdmitShellCompletion(ctx, mapping)
				offered = append(offered, mapping)
				accepted = append(accepted, ok)
				return ok
			})

			var delivered []conversation.ShellCompletion
			var deliveryErr error
			if mode == "worker canceled before claim" {
				deliveryErr = errors.New("synthetic delivery outcome unknown")
			}
			deliver := func(_ context.Context, mapping sqlite.FeishuMapping, event conversation.ShellCompletion) error {
				assert.Equal(t, original, mapping)
				delivered = append(delivered, event)
				return deliveryErr
			}
			if mode == "worker canceled before claim" {
				beforeClaim := make(chan struct{})
				result := make(chan error, 1)
				q = newInbox(ctx, fixtureConfig, nil)
				t.Cleanup(q.close)
				q.handleShell = func(ctx context.Context, mapping sqlite.FeishuMapping) {
					close(beforeClaim)
					<-ctx.Done()
					result <- h.deliverShellCompletion(ctx, mapping, deliver)
				}
				pollFeishuShellSource(t, ctx, source)
				require.Equal(t, []bool{true}, accepted)
				awaitShellRecoveryTest(t, ctx, beforeClaim)
				q.close()
				assert.ErrorIs(t, awaitShellRecoveryTest(t, ctx, result), context.Canceled)
				require.Empty(t, delivered)
			} else {
				pollFeishuShellSource(t, ctx, source)
				require.Equal(t, []bool{false}, accepted)
			}

			result := make(chan error, 1)
			q = newInbox(ctx, fixtureConfig, nil)
			t.Cleanup(q.close)
			q.handleShell = func(ctx context.Context, mapping sqlite.FeishuMapping) {
				result <- h.deliverShellCompletion(ctx, mapping, deliver)
			}
			pollFeishuShellSource(t, ctx, source)
			require.ErrorIs(t, awaitShellRecoveryTest(t, ctx, result), deliveryErr)
			q.close()
			require.Len(t, delivered, 1)
			assert.Equal(t, "original", delivered[0].ID)

			// Another retry pass offers no wake after the durable claim.
			pollFeishuShellSource(t, ctx, source)
			assert.Equal(t, []sqlite.FeishuMapping{original, original}, offered)
			assertShellRecoveryState(t, writer, scope, "live", conversation.ShellRunning)

			for _, mapping := range []sqlite.FeishuMapping{
				revoked, {Key: foreignKey, Scope: foreignScope},
				{Key: original.Key, Scope: seedShellRecoveryMapping(t, writer, "oc_other", false).Scope},
				{Key: original.Key, Scope: sqlite.FeishuScope{
					AppID: original.Scope.AppID, UserOpenID: original.Scope.UserOpenID,
					ChatID: original.Scope.ChatID, ChatKind: "p2p",
				}},
			} {
				assert.Error(t, h.deliverShellCompletion(ctx, mapping, deliver))
			}
			assert.Len(t, delivered, 1)
		})
	}
}

func TestQueuedShellCompletionRechecksGenerationAndAccess(t *testing.T) {
	for _, mode := range []string{"generation reset", "access revoked"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			writer, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "history.sqlite3"))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, writer.Close()) })
			mapping := seedShellRecoveryMapping(t, writer, "oc_group", true)
			seedPendingFeishuShell(t, writer, mapping.Key, "old")
			h := NewHistory(writer, fixtureConfig, nil)
			q := newInbox(ctx, fixtureConfig, nil)
			t.Cleanup(q.close)
			release := make(chan struct{})
			result := make(chan error, 1)
			q.handleShell = func(ctx context.Context, mapping sqlite.FeishuMapping) {
				select {
				case <-release:
				case <-ctx.Done():
				}
				result <- h.deliverShellCompletion(ctx, mapping, func(context.Context, sqlite.FeishuMapping, conversation.ShellCompletion) error {
					return errors.New("unexpected delivery")
				})
			}
			require.True(t, q.tryAdmitShellCompletion(ctx, mapping))
			if mode == "generation reset" {
				require.NoError(t, writer.ResetContext(ctx, mapping.Key))
			} else {
				h.cfg.GroupChatIDs = nil
			}
			close(release)
			err = awaitShellRecoveryTest(t, ctx, result)
			if mode == "access revoked" {
				require.ErrorContains(t, err, "unauthorized")
				// Verify revocation leaves the durable completion available.
				bound, err := writer.BindFeishuShellRecovery(ctx, mapping.Key, mapping.Scope, NewHistory(writer, fixtureConfig, nil).authorize)
				require.NoError(t, err)
				pending, err := bound.HasPendingShellCompletions(ctx)
				require.NoError(t, err)
				assert.True(t, pending)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func seedPendingFeishuShell(t *testing.T, writer *sqlite.Store, key conversation.Key, id string) {
	t.Helper()
	scope := conversation.ShellJobScope{Key: key}
	seedShellRecoveryJob(t, writer, scope, id)
	code := 0
	pending, err := writer.RecordShellExit(t.Context(), scope, conversation.ShellJob{
		ID: id, State: conversation.ShellExited, ExitCode: &code,
	})
	require.NoError(t, err)
	require.True(t, pending)
}

// Each call supplies one deterministic retry signal using the shared runtime's
// pending poll, without waiting for its wall clock or submitting user input.
func pollFeishuShellSource(t *testing.T, ctx context.Context, source timers.Source) {
	t.Helper()
	now := time.Unix(1, 0)
	targets, next, err := source.Discover(ctx, now, 0)
	require.NoError(t, err)
	require.Zero(t, next)
	for _, target := range targets {
		ops, err := target.Open(ctx)
		require.NoError(t, err)
		require.NoError(t, timers.Poll(ctx, ops, now, target.Wake))
	}
}
