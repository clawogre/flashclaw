package feishu

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

func TestShellRecoveryGateProcessLifetime(t *testing.T) {
	ctx := t.Context()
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
				<-release
			}
		}
		if ctx == waiterCtx {
			close(waiterAuthorized)
		}
		return history.authorize(ctx, scope)
	})

	type result struct {
		wake *shellRecoveryWake
		err  error
	}
	leader := make(chan result, 1)
	go func() {
		wake, err := gate.admit(leaderCtx, group)
		leader <- result{wake, err}
	}()
	<-recovering
	waiter := make(chan result, 1)
	go func() {
		wake, err := gate.admit(waiterCtx, group)
		waiter <- result{wake, err}
	}()
	<-waiterAuthorized
	cancelWaiter()
	gotWaiter := <-waiter
	close(release)
	gotLeader := <-leader
	require.ErrorIs(t, gotWaiter.err, context.Canceled)
	assert.Nil(t, gotWaiter.wake)
	require.NoError(t, gotLeader.err)
	require.NotNil(t, gotLeader.wake)
	assert.Equal(t, group, gotLeader.wake.mapping)
	assertShellRecoveryState(t, store, scope, "leftover", conversation.ShellInterruptedRestart)
	assertShellRecoveryState(t, store, telegram, "telegram", conversation.ShellRunning)

	seedShellRecoveryJob(t, store, scope, "live")
	var callers sync.WaitGroup
	start := make(chan struct{})
	for range 12 {
		callers.Go(func() {
			<-start
			wake, err := gate.admit(ctx, group)
			assert.NoError(t, err)
			assert.Nil(t, wake)
		})
	}
	close(start)
	callers.Wait()
	assertShellRecoveryState(t, store, scope, "live", conversation.ShellRunning)

	wake, err := gate.admit(ctx, other)
	require.NoError(t, err)
	assert.Nil(t, wake)
	for _, bad := range []sqlite.FeishuMapping{
		{Key: group.Key, Scope: other.Scope},
		{Key: other.Key, Scope: group.Scope},
		{Key: telegram.Key, Scope: group.Scope},
		{Key: conversation.Key{ThreadID: -1000}, Scope: group.Scope},
	} {
		wake, err := gate.admit(ctx, bad)
		assert.Error(t, err)
		assert.Nil(t, wake)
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
			wake, err := gate.admit(opCtx, group)
			require.Error(t, err)
			assert.Nil(t, wake)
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
			wake, err = gate.admit(ctx, group)
			require.NoError(t, err)
			require.NotNil(t, wake)
			assert.Equal(t, group, wake.mapping)
			assertShellRecoveryState(t, store, scope, "leftover", conversation.ShellInterruptedRestart)
			if mode == "canceled after commit" {
				assertShellRecoveryState(t, store, scope, "postcommit", conversation.ShellRunning)
			}

			cfg.GroupChatIDs = nil
			wake, err = gate.admit(ctx, group)
			assert.Error(t, err)
			assert.Nil(t, wake)
		})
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
