package feishu

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

func TestShellRecoveryGateProcessLifetime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store, err := sqlite.Open(ctx, path)
	require.NoError(t, err)
	group := seedShellRecoveryMapping(t, store, "oc_group", true)
	other := seedShellRecoveryMapping(t, store, "oc_private", false)
	scope := conversation.ShellJobScope{Key: group.Key}
	telegram := conversation.ShellJobScope{Key: conversation.Key{ChatID: -42, ThreadID: group.Key.ThreadID}}
	seedShellRecoveryJob(t, store, scope, "leftover")
	seedShellRecoveryJob(t, store, scope, "completion")
	seedShellRecoveryJob(t, store, telegram, "telegram")
	pending, err := store.RecordShellExit(ctx, scope, conversation.ShellJob{
		ID: "completion", State: conversation.ShellExited, ExitCode: new(0),
	})
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, store.Close())

	store, err = sqlite.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	history := NewHistory(store, fixtureConfig, nil)
	leaderCtx, cancelLeader := context.WithCancel(ctx)
	defer cancelLeader()
	waiterCtx, cancelWaiter := context.WithCancel(ctx)
	defer cancelWaiter()
	waiterAuthorized := make(chan struct{})
	recovering, release := make(chan struct{}), make(chan struct{})
	leaderChecks := 0
	gate := newShellRecoveryGate(store, func(ctx context.Context, scope sqlite.FeishuScope) bool {
		if ctx == leaderCtx {
			leaderChecks++
			// Pause at the transaction's final authorization check.
			if leaderChecks == 4 {
				close(recovering)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		}
		if ctx == waiterCtx {
			close(waiterAuthorized)
		}
		return history.authorize(ctx, scope)
	})

	unexpected := unexpectedShellRecoveryEnqueue(t)
	accepted := make(chan sqlite.FeishuMapping, 1)
	leader := make(chan error, 1)
	go func() {
		leader <- gate.admit(leaderCtx, group, func(_ context.Context, got sqlite.FeishuMapping) bool {
			accepted <- got
			return true
		})
	}()
	awaitShellRecoveryTest(t, ctx, recovering)
	waiter := make(chan error, 1)
	go func() {
		waiter <- gate.admit(waiterCtx, group, unexpected)
	}()
	awaitShellRecoveryTest(t, ctx, waiterAuthorized)
	cancelWaiter()
	gotWaiter := awaitShellRecoveryTest(t, ctx, waiter)
	close(release)
	require.ErrorIs(t, gotWaiter, context.Canceled)
	require.NoError(t, awaitShellRecoveryTest(t, ctx, leader))
	assert.Equal(t, group, awaitShellRecoveryTest(t, ctx, accepted))
	assertShellRecoveryState(t, store, scope, "leftover", conversation.ShellInterruptedRestart)
	assertShellRecoveryState(t, store, telegram, "telegram", conversation.ShellRunning)

	seedShellRecoveryJob(t, store, scope, "live")
	var callers sync.WaitGroup
	start := make(chan struct{})
	for range 12 {
		callers.Go(func() {
			<-start
			assert.NoError(t, gate.admit(ctx, group, unexpected))
		})
	}
	close(start)
	callers.Wait()
	assertShellRecoveryState(t, store, scope, "live", conversation.ShellRunning)

	require.NoError(t, gate.admit(ctx, other, unexpected))
	for _, bad := range []sqlite.FeishuMapping{
		{Key: group.Key, Scope: other.Scope},
		{Key: other.Key, Scope: group.Scope},
		{Key: telegram.Key, Scope: group.Scope},
		{Key: conversation.Key{ThreadID: -1000}, Scope: group.Scope},
	} {
		assert.Error(t, gate.admit(ctx, bad, unexpected))
	}
	topics, err := store.PendingShellCompletionTopics(ctx, group.Key.ChatID, 10)
	require.NoError(t, err)
	assert.Equal(t, []int{group.Key.ThreadID}, topics)
	assertShellRecoveryState(t, store, scope, "live", conversation.ShellRunning)
}

func TestShellRecoveryGateDeniedAdmission(t *testing.T) {
	for _, mode := range []string{"revoked before commit", "canceled before commit", "canceled after commit"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "history.sqlite3"))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })
			group := seedShellRecoveryMapping(t, store, "oc_group", true)
			scope := conversation.ShellJobScope{Key: group.Key}
			seedShellRecoveryJob(t, store, scope, "leftover")
			seedShellRecoveryJob(t, store, scope, "completion")
			pending, err := store.RecordShellExit(ctx, scope, conversation.ShellJob{
				ID: "completion", State: conversation.ShellExited, ExitCode: new(0),
			})
			require.NoError(t, err)
			require.True(t, pending)

			opCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			cfg := fixtureConfig
			checks := 0
			gate := newShellRecoveryGate(store, func(ctx context.Context, scope sqlite.FeishuScope) bool {
				if ctx == opCtx {
					checks++
					// Check four precedes commit and check five precedes admission.
					switch {
					case mode == "revoked before commit" && checks == 4:
						cfg.GroupChatIDs = nil
					case mode == "canceled before commit" && checks == 4,
						mode == "canceled after commit" && checks == 5:
						cancel()
					}
				}
				return allowsScope(cfg, scope)
			})
			unexpected := unexpectedShellRecoveryEnqueue(t)
			err = gate.admit(opCtx, group, unexpected)
			require.Error(t, err)
			state := conversation.ShellRunning
			if mode != "revoked before commit" {
				assert.ErrorIs(t, err, context.Canceled)
			}
			if mode == "canceled after commit" {
				state = conversation.ShellInterruptedRestart
			}
			assertShellRecoveryState(t, store, scope, "leftover", state)

			cfg.GroupChatIDs = fixtureConfig.GroupChatIDs
			if mode == "canceled after commit" {
				seedShellRecoveryJob(t, store, scope, "postcommit")
			}
			accepted := 0
			require.NoError(t, gate.admit(ctx, group, func(_ context.Context, got sqlite.FeishuMapping) bool {
				assert.Equal(t, group, got)
				accepted++
				return true
			}))
			assert.Equal(t, 1, accepted)
			assertShellRecoveryState(t, store, scope, "leftover", conversation.ShellInterruptedRestart)
			if mode == "canceled after commit" {
				assertShellRecoveryState(t, store, scope, "postcommit", conversation.ShellRunning)
			}

			cfg.GroupChatIDs = nil
			assert.Error(t, gate.admit(ctx, group, unexpected))
		})
	}
}

func TestShellRecoveryGateRetriesUnacceptedWake(t *testing.T) {
	for _, mode := range []string{"rejected", "canceled before acceptance"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "history.sqlite3"))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })
			group := seedShellRecoveryMapping(t, store, "oc_group", true)
			other := seedShellRecoveryMapping(t, store, "oc_private", false)
			scope := conversation.ShellJobScope{Key: group.Key}
			seedShellRecoveryJob(t, store, scope, "completion")
			pending, err := store.RecordShellExit(ctx, scope, conversation.ShellJob{
				ID: "completion", State: conversation.ShellExited, ExitCode: new(0),
			})
			require.NoError(t, err)
			require.True(t, pending)

			cfg := fixtureConfig
			gate := newShellRecoveryGate(store, func(_ context.Context, scope sqlite.FeishuScope) bool {
				return allowsScope(cfg, scope)
			})
			firstCtx, cancelFirst := context.WithCancel(ctx)
			defer cancelFirst()
			entered := make(chan sqlite.FeishuMapping, 1)
			reject := make(chan struct{})
			first := make(chan error, 1)
			go func() {
				first <- gate.admit(firstCtx, group, func(ctx context.Context, got sqlite.FeishuMapping) bool {
					entered <- got
					select {
					case <-reject:
					case <-ctx.Done():
					}
					return false
				})
			}()
			assert.Equal(t, group, awaitShellRecoveryTest(t, ctx, entered))

			// The callback is still in flight. Other admissions and the main
			// SQLite writer must be available while it waits.
			unexpected := unexpectedShellRecoveryEnqueue(t)
			overlap := make(chan error, 1)
			unrelated := make(chan error, 1)
			go func() { overlap <- gate.admit(ctx, group, unexpected) }()
			go func() { unrelated <- gate.admit(ctx, other, unexpected) }()
			require.NoError(t, awaitShellRecoveryTest(t, ctx, overlap))
			require.NoError(t, awaitShellRecoveryTest(t, ctx, unrelated))
			created, err := store.CreateShellJob(ctx, scope, "live", "")
			require.NoError(t, err)
			require.True(t, created)

			if mode == "rejected" {
				close(reject)
				require.NoError(t, awaitShellRecoveryTest(t, ctx, first))
			} else {
				cancelFirst()
				require.ErrorIs(t, awaitShellRecoveryTest(t, ctx, first), context.Canceled)
			}

			cfg.GroupChatIDs = nil
			require.Error(t, gate.admit(ctx, group, unexpected))
			cfg.GroupChatIDs = fixtureConfig.GroupChatIDs
			cancelFirst()
			require.ErrorIs(t, gate.admit(firstCtx, group, unexpected), context.Canceled)

			retryCtx, cancelRetry := context.WithCancel(ctx)
			defer cancelRetry()
			accepted := 0
			err = gate.admit(retryCtx, group, func(_ context.Context, got sqlite.FeishuMapping) bool {
				assert.Equal(t, group, got)
				accepted++
				cancelRetry() // The synthetic queue already accepted the wake.
				return true
			})
			assert.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, 1, accepted)
			require.NoError(t, gate.admit(ctx, group, unexpected))
			require.NoError(t, gate.admit(ctx, other, unexpected))
			assertShellRecoveryState(t, store, scope, "live", conversation.ShellRunning)
			topics, err := store.PendingShellCompletionTopics(ctx, group.Key.ChatID, 10)
			require.NoError(t, err)
			assert.Equal(t, []int{group.Key.ThreadID}, topics)
		})
	}
}

func unexpectedShellRecoveryEnqueue(t *testing.T) enqueueShellRecoveryWake {
	t.Helper()
	return func(_ context.Context, mapping sqlite.FeishuMapping) bool {
		t.Errorf("unexpected shell recovery wake for %v", mapping)
		return false
	}
}

func awaitShellRecoveryTest[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-ctx.Done():
		t.Fatal("waiting for shell recovery test:", ctx.Err())
		var zero T
		return zero
	}
}

func seedShellRecoveryMapping(t *testing.T, store *sqlite.Store, chat string, group bool) sqlite.FeishuMapping {
	t.Helper()
	scope := scopeFor(fixtureConfig, incoming{chat: chat, group: group})
	key, err := store.ResolveFeishuKey(t.Context(), scope)
	require.NoError(t, err)
	return sqlite.FeishuMapping{Key: key, Scope: scope}
}

func seedShellRecoveryJob(t *testing.T, store *sqlite.Store, scope conversation.ShellJobScope, id string) {
	t.Helper()
	created, err := store.CreateShellJob(t.Context(), scope, id, "")
	require.NoError(t, err)
	require.True(t, created)
}

func assertShellRecoveryState(t *testing.T, store *sqlite.Store, scope conversation.ShellJobScope, id string, state conversation.ShellJobState) {
	t.Helper()
	job, err := store.ReadShellJob(t.Context(), scope, id)
	require.NoError(t, err)
	assert.Equal(t, state, job.State)
}
