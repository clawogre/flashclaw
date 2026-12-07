//go:build unix

package feishu

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

func shellFixtureArgs(t *testing.T, command string) string {
	t.Helper()
	args, err := json.Marshal(tools.ShellArgs{Command: command, Description: "Run an isolated fixture"})
	require.NoError(t, err)
	return string(args)
}

func offeredShell(ctx context.Context) bool {
	bound := tools.ForTurn(ctx, nil)
	return bound != nil && slices.ContainsFunc(bound.Definitions(), func(def tools.Definition) bool { return def.Name == "exec_shell" })
}

func TestFeishuTextShellExecution(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) {
			ctx, logger := t.Context(), zap.NewNop()
			store, _ := openTickerFixture(t)
			history := NewHistory(store, fixtureConfig, logger)
			evt := fixtureEvent(t)
			if kind == "group" {
				fixtureGroup(evt.Event.Message)
			}
			in, ok := accept(fixtureConfig, evt)
			require.True(t, ok)
			workspace := t.TempDir()
			executor := newShellExecution(ctx, history, workspace, logger)
			t.Cleanup(executor.executor.Close)
			var requests int
			var replies []incoming
			b := bot{cfg: fixtureConfig, history: history, logger: logger, shells: executor,
				model: modelFunc(func(modelCtx context.Context, _ []conversation.Message) (string, error) {
					requests++
					require.True(t, offeredShell(modelCtx))
					bound := tools.ForTurn(modelCtx, nil)
					args := shellFixtureArgs(t, `printf 'fixture stdout'; printf 'fixture stderr' >&2; exit 7`)
					assert.JSONEq(t, `{"exit_code":7,"stdout":"fixture stdout","stderr":"fixture stderr","truncated":false}`, bound.Execute(modelCtx, "exec_shell", args).Output)
					args = shellFixtureArgs(t, `printf 'ok'`)
					assert.JSONEq(t, `{"exit_code":0,"stdout":"ok","stderr":"","truncated":false}`, bound.Execute(modelCtx, "exec_shell", args).Output)
					return "verified", nil
				}),
				reply: func(_ context.Context, target incoming, _ string) error {
					replies = append(replies, target)
					return nil
				},
			}
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			evt.Event.Sender.SenderId.OpenId = new("ou_other")
			denied, ok := accept(fixtureConfig, evt)
			require.False(t, ok)
			b.turn(ctx, denied)
			if kind == "group" {
				evt.Event.Sender.SenderId.OpenId = new(fixtureConfig.UserOpenID)
				evt.Event.Message.ChatId = new("oc_unlisted")
				denied, ok := accept(fixtureConfig, evt)
				require.False(t, ok)
				b.turn(ctx, denied)
			}
			assert.Zero(t, requests)
			b.turn(ctx, in)
			assert.Equal(t, 1, requests)
			assert.Equal(t, []incoming{in}, replies)
		})
	}
}

func TestFeishuShellHandoffAfterQuotedTimerFollowUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	logger := zap.NewNop()
	ctx = tools.WithShellHandoffDelayForTest(ctx, 0)
	store, _ := openTickerFixture(t)
	history := NewHistory(store, fixtureConfig, logger)
	executor := newShellExecution(ctx, history, t.TempDir(), logger)
	t.Cleanup(executor.executor.Close)
	in, ok := accept(fixtureConfig, fixtureEvent(t))
	require.True(t, ok)
	scope := scopeFor(fixtureConfig, in)
	followUp := in
	followUp.id, followUp.text, followUp.quotedTimer = "om_next", "quoted timer fixture", true
	l := &lane{waiting: []laneWork{{message: followUp}}}
	queued := queuedTurnContext{Context: ctx, inbox: &inbox{pending: 1}, lane: l, scope: scope}
	var started conversation.ShellJob
	b := bot{cfg: fixtureConfig, history: history, logger: logger, shells: executor,
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			batch, err := conversation.TakeFollowUps(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{followUp.text}, batch)
			set := tools.ForTurn(ctx, nil)
			output := set.Execute(ctx, "exec_shell", shellFixtureArgs(t, "exec sleep 30")).Output
			require.NoError(t, json.Unmarshal([]byte(output), &started))
			require.NotEmpty(t, started.ID, output)
			require.Equal(t, conversation.ShellRunning, started.State)
			return "handed off", nil
		}),
		reply: func(context.Context, incoming, string) error { return nil },
	}
	b.turn(queued, in)
	require.NotEmpty(t, started.ID)
	key, err := store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	job, err := store.ReadShellJob(ctx, conversation.ShellJobScope{Key: key}, started.ID)
	require.NoError(t, err)
	require.Equal(t, conversation.ShellRunning, job.State)
}

func TestFeishuShellQueryRecoversAfterRestartWithoutExecution(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) {
			const (
				oldID      = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
				leftoverID = "BBBBBBBBBBBBBBBBBBBBBBBBBB"
				otherID    = "CCCCCCCCCCCCCCCCCCCCCCCCCC"
				telegramID = "DDDDDDDDDDDDDDDDDDDDDDDDDD"
				missing    = `{"error":"shell job not found in this session"}`
			)
			ctx, logger := t.Context(), zap.NewNop()
			evt := fixtureEvent(t)
			if kind == "group" {
				fixtureGroup(evt.Event.Message)
			}
			in, ok := accept(fixtureConfig, evt)
			require.True(t, ok)
			scope := scopeFor(fixtureConfig, in)
			path := filepath.Join(t.TempDir(), "history.sqlite3")
			telegram := conversation.ShellJobScope{ChatID: 44}
			owned, other := func() (conversation.ShellJobScope, conversation.ShellJobScope) {
				previous, err := sqlite.Open(ctx, path)
				require.NoError(t, err)
				defer func() { assert.NoError(t, previous.Close()) }()
				key, err := previous.ResolveFeishuKey(ctx, scope)
				require.NoError(t, err)
				seedShellRecoveryJob(t, previous, conversation.ShellJobScope{Key: key}, oldID)
				require.NoError(t, previous.ResetContext(ctx, key))
				generation, err := previous.ShellGeneration(ctx, key)
				require.NoError(t, err)
				require.Positive(t, generation)
				owned := conversation.ShellJobScope{Key: key, Generation: generation}
				other := conversation.ShellJobScope{Key: seedShellRecoveryMapping(t, previous, "oc_other", false).Key}
				// Persist running rows without creating any process or recording an exit.
				seedShellRecoveryJob(t, previous, owned, leftoverID)
				seedShellRecoveryJob(t, previous, other, otherID)
				seedShellRecoveryJob(t, previous, telegram, telegramID)
				return owned, other
			}()

			store, err := sqlite.Open(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })
			history := NewHistory(store, fixtureConfig, logger)
			workspace := t.TempDir()
			executor := newShellExecution(ctx, history, workspace, logger)
			t.Cleanup(executor.executor.Close)
			var replies int
			b := bot{cfg: fixtureConfig, history: history, logger: logger, shells: executor,
				model: modelFunc(func(modelCtx context.Context, _ []conversation.Message) (string, error) {
					bound := tools.ForTurn(modelCtx, nil)
					require.NotNil(t, bound)
					query := func(id string) string {
						return bound.Execute(modelCtx, "query_shell", `{"id":"`+id+`"}`).Output
					}
					for _, id := range []string{oldID, otherID, telegramID} {
						assert.JSONEq(t, missing, query(id))
					}
					assertShellRecoveryState(t, store, owned, leftoverID, conversation.ShellRunning)
					var job conversation.ShellJob
					require.NoError(t, json.Unmarshal([]byte(query(leftoverID)), &job))
					assert.Equal(t, leftoverID, job.ID)
					assert.Equal(t, conversation.ShellInterruptedRestart, job.State)
					return "checked", nil
				}),
				reply: func(_ context.Context, target incoming, _ string) error {
					replies++
					assert.Equal(t, in, target)
					return nil
				},
			}
			b.turn(ctx, in)
			require.Equal(t, 1, replies)
			assertShellRecoveryState(t, store, owned, leftoverID, conversation.ShellInterruptedRestart)
			assertShellRecoveryState(t, store, other, otherID, conversation.ShellRunning)
			assertShellRecoveryState(t, store, telegram, telegramID, conversation.ShellRunning)
		})
	}
}

func TestFeishuShellHandoffRetainsOriginalProcessAndScope(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) { checkFeishuShellHandoff(t, kind) })
	}
}

func checkFeishuShellHandoff(t *testing.T, kind string) {
	t.Helper()
	ctx, logger := t.Context(), zap.NewNop()
	ctx = tools.WithShellHandoffDelayForTest(ctx, 100*time.Millisecond)
	ctx = tools.WithShellQueryWaitForTest(ctx, 10*time.Millisecond)
	store, _ := openTickerFixture(t)
	history := NewHistory(store, fixtureConfig, logger)
	workspace := t.TempDir()
	executor := newShellExecution(ctx, history, workspace, logger)
	t.Cleanup(executor.executor.Close)
	evt := fixtureEvent(t)
	if kind == "group" {
		fixtureGroup(evt.Event.Message)
	}
	in, ok := accept(fixtureConfig, evt)
	require.True(t, ok)
	scope := scopeFor(fixtureConfig, in)
	key, err := store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	other := scope
	other.ChatID, other.ChatKind = "oc_other", "p2p"
	otherKey, err := store.ResolveFeishuKey(ctx, other)
	require.NoError(t, err)
	assert.False(t, offeredShell(executor.bind(ctx, key, other)))
	assert.False(t, offeredShell(executor.bind(ctx, conversation.Key{ChatID: 44}, scope)))

	// Keep the original command alive through handoff without depending on its
	// exact startup time. If restarted, the end-to-end marker contains two lines.
	const command = `printf 'start\n' >> start-marker; while [[ ! -f release-marker ]]; do sleep 0.05; done; printf 'fixture done'`
	boundCtx := executor.bind(ctx, key, scope)
	require.True(t, offeredShell(boundCtx))
	bound := tools.ForTurn(boundCtx, nil)
	launch := bound.Execute(boundCtx, "exec_shell", shellFixtureArgs(t, command)).Output
	var started conversation.ShellJob
	require.NoError(t, json.Unmarshal([]byte(launch), &started))
	require.NotEmpty(t, started.ID, launch)
	assert.Equal(t, conversation.ShellRunning, started.State)
	owned := conversation.ShellJobScope{Key: key}
	got, err := store.ReadShellJob(ctx, owned, started.ID)
	require.NoError(t, err)
	assert.Equal(t, conversation.ShellRunning, got.State)
	for _, foreign := range []conversation.ShellJobScope{
		{Key: otherKey}, {Key: key, Generation: 1}, {ChatID: 44},
	} {
		_, err := store.ReadShellJob(ctx, foreign, started.ID)
		assert.ErrorIs(t, err, conversation.ErrShellJobNotFound)
	}
	b := bot{history: history, shells: executor}
	queryCtx := b.prepareShellQuery(ctx, key, scope)(ctx)
	query := tools.ForTurn(queryCtx, nil)
	require.NotNil(t, query)
	assert.False(t, offeredShell(queryCtx))
	args, err := json.Marshal(map[string]string{"id": started.ID})
	require.NoError(t, err)
	read := func() conversation.ShellJob {
		t.Helper()
		var job conversation.ShellJob
		output := query.Execute(queryCtx, "query_shell", string(args)).Output
		require.NoError(t, json.Unmarshal([]byte(output), &job))
		require.Equal(t, started.ID, job.ID, output)
		return job
	}
	assert.Equal(t, conversation.ShellRunning, read().State)
	otherCtx := b.prepareShellQuery(ctx, otherKey, other)(ctx)
	otherQuery := tools.ForTurn(otherCtx, nil)
	require.NotNil(t, otherQuery)
	const notFound = `{"error":"shell job not found in this session"}`
	assert.JSONEq(t, notFound, otherQuery.Execute(otherCtx, "query_shell", string(args)).Output)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "release-marker"), []byte{}, 0o600))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		job, err := store.ReadShellJob(ctx, owned, started.ID)
		assert.NoError(c, err)
		assert.Equal(c, conversation.ShellExited, job.State)
		assert.Equal(c, "fixture done", job.Stdout)
	}, 5*time.Second, 20*time.Millisecond)
	finished := read()
	assert.Equal(t, conversation.ShellExited, finished.State)
	assert.Equal(t, "fixture done", finished.Stdout)
	require.NotNil(t, finished.ExitCode)
	assert.Zero(t, *finished.ExitCode)
	require.NoError(t, store.ResetContext(ctx, key))
	assert.JSONEq(t, notFound, query.Execute(queryCtx, "query_shell", string(args)).Output)
	starts, err := os.ReadFile(filepath.Join(workspace, "start-marker"))
	require.NoError(t, err)
	assert.Equal(t, "start\n", string(starts))
}

func TestFeishuShellExecutionRechecksAccessAndGeneration(t *testing.T) {
	for _, change := range []string{"revoke", "reset", "cancel"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store, _ := openTickerFixture(t)
			logger := zap.NewNop()
			history := NewHistory(store, fixtureConfig, logger)
			in, ok := accept(fixtureConfig, fixtureEvent(t))
			require.True(t, ok)
			scope := scopeFor(fixtureConfig, in)
			key, err := store.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)
			workspace := t.TempDir()
			executor := newShellExecution(ctx, history, workspace, logger)
			t.Cleanup(executor.executor.Close)
			observed := tools.WithActivitySink(ctx, func(name, _ string) {
				require.Equal(t, "exec_shell", name)
				switch change {
				case "revoke":
					history.cfg.UserOpenID = "ou_other"
				case "reset":
					require.NoError(t, store.ResetContext(ctx, key))
				case "cancel":
					cancel()
				}
			})
			boundCtx := executor.bind(observed, key, scope)
			require.True(t, offeredShell(boundCtx))
			bound := tools.ForTurn(boundCtx, nil)
			result := bound.Execute(boundCtx, "exec_shell", shellFixtureArgs(t, `printf 'should not run' > marker`))
			assert.Contains(t, result.Output, `"error":`)
			assert.NoFileExists(t, filepath.Join(workspace, "marker"))
		})
	}
}
