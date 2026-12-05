package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestFeishuShellRecoveryIsolation(t *testing.T) {
	private := FeishuScope{AppID: "cli_main", UserOpenID: "ou_owner", ChatID: "oc_private", ChatKind: "p2p"}
	group := FeishuScope{AppID: private.AppID, UserOpenID: private.UserOpenID, ChatID: "oc_allowed", ChatKind: "group"}
	unlisted := group
	unlisted.ChatID = "oc_unlisted"
	otherApp, otherAccount := group, group
	otherApp.AppID = "cli_other"
	otherAccount.UserOpenID = "ou_other"
	authorize := func(_ context.Context, scope FeishuScope) bool { return scope == private || scope == group }

	for _, target := range []FeishuScope{private, group} {
		t.Run(target.ChatKind, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t, filepath.Join(t.TempDir(), "history.sqlite3"))
			keys := make(map[FeishuScope]conversation.Key)
			for _, scope := range []FeishuScope{private, group, unlisted, otherApp, otherAccount} {
				key, err := s.ResolveFeishuKey(ctx, scope)
				require.NoError(t, err)
				require.Zero(t, key.ChatID)
				keys[scope] = key
			}
			key := keys[target]
			// Include a Telegram key with the same thread ID to verify both columns.
			neighbors := []conversation.Key{{ChatID: -42, ThreadID: key.ThreadID}, {ChatID: -42, ThreadID: 7}}
			for scope, mappedKey := range keys {
				if scope != target {
					neighbors = append(neighbors, mappedKey)
				}
			}

			type jobs struct {
				scope      conversation.ShellJobScope
				running    string
				completion conversation.ShellJob
			}
			seed := func(key conversation.Key, prefix string) jobs {
				t.Helper()
				scope := conversation.ShellJobScope{Key: key}
				code := 23
				job := conversation.ShellJob{ID: prefix + "-exit", State: conversation.ShellExited, ExitCode: &code, Stdout: "fixture"}
				createCompletionJob(t, s, scope, prefix+"-running")
				createCompletionJob(t, s, scope, job.ID)
				pending, err := s.RecordShellExit(ctx, scope, job)
				require.NoError(t, err)
				require.True(t, pending)
				return jobs{scope: scope, running: prefix + "-running", completion: job}
			}
			want := seed(key, "target")
			others := make([]jobs, 0, len(neighbors))
			for i, other := range neighbors {
				others = append(others, seed(other, fmt.Sprintf("neighbor-%d", i)))
			}

			bound, err := s.BindFeishuShellRecovery(ctx, key, target, authorize)
			require.NoError(t, err)
			checkJobs := func(j jobs, state conversation.ShellJobState, pending int) {
				t.Helper()
				got, err := s.ReadShellJob(ctx, j.scope, j.running)
				require.NoError(t, err)
				assert.Equal(t, conversation.ShellJob{ID: j.running, State: state}, got)
				got, err = s.ReadShellJob(ctx, j.scope, j.completion.ID)
				require.NoError(t, err)
				assert.Equal(t, j.completion, got)
				var queued int
				err = s.conn.QueryRowContext(ctx, "SELECT completion_pending FROM shell_jobs WHERE id = ?", j.completion.ID).Scan(&queued)
				require.NoError(t, err)
				assert.Equal(t, pending, queued)
			}
			for range 2 {
				pending, err := bound.RecoverShellJobs(ctx)
				require.NoError(t, err)
				assert.True(t, pending)
				checkJobs(want, conversation.ShellInterruptedRestart, 1)
				for _, other := range others {
					checkJobs(other, conversation.ShellRunning, 1)
				}
			}
			require.NoError(t, s.ResetContext(ctx, key))
			var queued int
			err = s.conn.QueryRowContext(ctx, "SELECT completion_pending FROM shell_jobs WHERE id = ?", want.completion.ID).Scan(&queued)
			require.NoError(t, err)
			require.Zero(t, queued)
			pending, err := bound.RecoverShellJobs(ctx)
			require.NoError(t, err)
			assert.False(t, pending)

			// Simulate a stale queued row to exercise the generation predicate
			// independently of the reset path's queue clearing.
			_, err = s.conn.ExecContext(ctx, "UPDATE shell_jobs SET completion_pending = 1 WHERE id = ?", want.completion.ID)
			require.NoError(t, err)
			pending, err = bound.RecoverShellJobs(ctx)
			require.NoError(t, err)
			assert.False(t, pending)
			pending, err = bound.HasPendingShellCompletions(ctx)
			require.NoError(t, err)
			assert.False(t, pending)
			events, err := bound.ClaimShellCompletions(ctx, 1)
			require.NoError(t, err)
			assert.Empty(t, events)
			err = s.conn.QueryRowContext(ctx, "SELECT completion_pending FROM shell_jobs WHERE id = ?", want.completion.ID).Scan(&queued)
			require.NoError(t, err)
			assert.Equal(t, 1, queued)
			for _, other := range others {
				checkJobs(other, conversation.ShellRunning, 1)
			}
		})
	}
}

func TestFeishuShellRecoveryAuthorization(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "history.sqlite3"))
	group := FeishuScope{AppID: "cli_main", UserOpenID: "ou_owner", ChatID: "oc_allowed", ChatKind: "group"}
	key, err := s.ResolveFeishuKey(ctx, group)
	require.NoError(t, err)
	allow := func(context.Context, FeishuScope) bool { return true }
	for _, scope := range []FeishuScope{
		{AppID: "cli_other", UserOpenID: group.UserOpenID, ChatID: group.ChatID, ChatKind: group.ChatKind},
		{AppID: group.AppID, UserOpenID: "ou_other", ChatID: group.ChatID, ChatKind: group.ChatKind},
		{AppID: group.AppID, UserOpenID: group.UserOpenID, ChatID: "oc_other", ChatKind: group.ChatKind},
		{AppID: group.AppID, UserOpenID: group.UserOpenID, ChatID: group.ChatID, ChatKind: "p2p"},
	} {
		bound, err := s.BindFeishuShellRecovery(ctx, key, scope, allow)
		assert.Error(t, err)
		assert.Nil(t, bound)
	}
	missing := conversation.Key{ThreadID: -1000}
	_, err = s.BindFeishuShellRecovery(ctx, missing, group, allow)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = s.LoadFeishuScope(ctx, missing)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = s.BindFeishuShellRecovery(ctx, conversation.Key{ChatID: -42, ThreadID: key.ThreadID}, group, allow)
	require.Error(t, err)
	_, err = s.BindFeishuShellRecovery(ctx, key, group, nil)
	require.Error(t, err)
	_, err = s.BindFeishuShellRecovery(ctx, key, group, func(context.Context, FeishuScope) bool { return false })
	require.Error(t, err)

	scope := conversation.ShellJobScope{Key: key}
	createCompletionJob(t, s, scope, "running")
	for _, tc := range []struct {
		name     string
		revoke   bool
		cancel   bool
		atCommit bool
	}{
		{name: "revoked before recovery", revoke: true},
		{name: "canceled before recovery", cancel: true},
		{name: "revoked before commit", revoke: true, atCommit: true},
		{name: "canceled before commit", cancel: true, atCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			checks := 0
			bound, err := s.BindFeishuShellRecovery(opCtx, key, group, func(_ context.Context, scope FeishuScope) bool {
				checks++
				switch {
				case checks == 2 && !tc.atCommit && tc.revoke:
					return false
				case checks == 3 && tc.atCommit:
					if tc.cancel {
						cancel()
					}
					return !tc.revoke
				default:
					return scope == group
				}
			})
			require.NoError(t, err)
			if tc.cancel && !tc.atCommit {
				cancel()
			}
			pending, err := bound.RecoverShellJobs(opCtx)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.Error(t, err)
			}
			assert.False(t, pending)
			got, err := s.ReadShellJob(t.Context(), scope, "running")
			require.NoError(t, err)
			assert.Equal(t, conversation.ShellRunning, got.State)
		})
	}
}
