package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

func TestFeishuMessageShellQuery(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			store, reader := openTickerFixture(t)
			evt := fixtureEvent(t)
			if kind == "group" {
				fixtureGroup(evt.Event.Message)
			}
			in, ok := accept(fixtureConfig, evt)
			require.True(t, ok)
			scope := scopeFor(fixtureConfig, in)
			key, err := store.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)

			const missing = `{"error":"shell job not found in this session"}`
			otherKind := "group"
			if in.group {
				otherKind = "p2p"
			}
			sequence := 0
			seed := func(jobScope conversation.ShellJobScope, running bool) conversation.ShellJob {
				t.Helper()
				sequence++
				job := conversation.ShellJob{
					ID: fmt.Sprintf("AAAAAAAAAAAAAAAAAAAAAAAAAA%c", 'A'+sequence), Name: "synthetic check",
					State: conversation.ShellExited, ExitCode: new(7),
					Stdout: "fixture stdout", Stderr: "fixture stderr", Truncated: true,
				}
				created, err := store.CreateShellJob(ctx, jobScope, job.ID, job.Name)
				require.NoError(t, err)
				require.True(t, created)
				if running {
					job.State, job.ExitCode = conversation.ShellRunning, nil
					require.NoError(t, store.SaveShellJob(ctx, jobScope, job))
				} else {
					queued, err := store.RecordShellExit(ctx, jobScope, job)
					require.NoError(t, err)
					require.True(t, queued)
				}
				return job
			}

			old := seed(conversation.ShellJobScope{Key: key}, false)
			require.NoError(t, store.ResetContext(ctx, key))
			generation, err := store.ShellGeneration(ctx, key)
			require.NoError(t, err)
			require.Positive(t, generation)
			jobScope := conversation.ShellJobScope{Key: key, Generation: generation}
			finished := seed(jobScope, false)
			legacy := finished
			finished.ID = generatedid.New(generatedid.Job)
			created, err := store.CreateShellJob(ctx, jobScope, finished.ID, finished.Name)
			require.NoError(t, err)
			require.True(t, created)
			require.NoError(t, store.SaveShellJob(ctx, jobScope, finished))
			running := seed(jobScope, true)
			telegramScope := conversation.ShellJobScope{ChatID: 123}
			foreign := []string{old.ID, seed(telegramScope, false).ID}
			for _, other := range []sqlite.FeishuScope{
				{AppID: scope.AppID, UserOpenID: scope.UserOpenID, ChatKind: kind, ChatID: "oc_other"},
				{AppID: "cli_other", UserOpenID: scope.UserOpenID, ChatKind: kind, ChatID: scope.ChatID},
				{AppID: scope.AppID, UserOpenID: "ou_other", ChatKind: kind, ChatID: scope.ChatID},
				{AppID: scope.AppID, UserOpenID: scope.UserOpenID, ChatKind: otherKind, ChatID: scope.ChatID},
			} {
				otherKey, err := store.ResolveFeishuKey(ctx, other)
				require.NoError(t, err)
				foreign = append(foreign, seed(conversation.ShellJobScope{Key: otherKey}, false).ID)
			}

			history := NewHistory(store, fixtureConfig, zap.NewNop())
			require.Nil(t, history.bindShellQuery(ctx, key, sqlite.FeishuScope{AppID: scope.AppID, UserOpenID: scope.UserOpenID, ChatKind: kind, ChatID: "oc_missing"}))
			var requests, replies int
			var progress string
			b := bot{cfg: fixtureConfig, history: history, logger: zap.NewNop(), imageRoot: t.TempDir(),
				cards: &progressCards{
					create: func(_ context.Context, _, content string) (string, error) {
						progress = content
						return "om_progress", nil
					},
					update: func(_ context.Context, _, content string) error {
						progress = content
						return nil
					},
				},
				model: modelFunc(func(modelCtx context.Context, _ []conversation.Message) (string, error) {
					requests++
					bound := tools.ForTurn(modelCtx, nil)
					require.NotNil(t, bound)
					defs := bound.Definitions()
					queryIndex := slices.IndexFunc(defs, func(def tools.Definition) bool { return def.Name == "query_shell" })
					require.NotEqual(t, -1, queryIndex)
					assert.NotContains(t, defs[queryIndex].Description, "wait")
					assert.JSONEq(t, `{"type":"object","additionalProperties":false,"required":["id"],"properties":{"id":{"type":"string","pattern":"^(job_[A-Za-z0-9_-]{16}|[A-Z2-7]{26,})$"}}}`, string(defs[queryIndex].Parameters))
					assert.False(t, slices.ContainsFunc(defs, func(def tools.Definition) bool { return def.Name == "exec_shell" }))
					assert.JSONEq(t, `{"error":"unknown tool"}`, bound.Execute(modelCtx, "exec_shell", `{}`).Output)

					query := func(ctx context.Context, id string) string {
						return bound.Execute(ctx, "query_shell", fmt.Sprintf(`{"id":%q}`, id)).Output
					}
					want, err := json.Marshal(finished)
					require.NoError(t, err)
					assert.JSONEq(t, string(want), query(modelCtx, finished.ID))
					legacyJSON, err := json.Marshal(legacy)
					require.NoError(t, err)
					assert.JSONEq(t, string(legacyJSON), query(modelCtx, legacy.ID))
					assert.JSONEq(t, missing, query(modelCtx, generatedid.New(generatedid.Turn)))
					assert.JSONEq(t, `{"error":"shell job state is unavailable"}`, query(modelCtx, running.ID))
					for _, id := range foreign {
						assert.JSONEq(t, missing, query(modelCtx, id))
					}
					assert.JSONEq(t, missing, query(modelCtx, "ZZZZZZZZZZZZZZZZZZZZZZZZZZ"))
					assert.Contains(t, bound.Execute(modelCtx, "query_shell", fmt.Sprintf(`{"id":%q,"scope":{}}`, finished.ID)).Output, "invalid tool arguments")
					canceled, cancel := context.WithCancel(modelCtx)
					cancel()
					assert.JSONEq(t, `{"error":"tool call canceled"}`, query(canceled, finished.ID))

					// Change the in-memory authorization after creating the turn.
					original := history.cfg
					if kind == "group" {
						history.cfg.GroupChatIDs = nil
					} else {
						history.cfg.UserOpenID = "ou_other"
					}
					assert.JSONEq(t, missing, query(modelCtx, finished.ID))
					history.cfg = original
					return "checked", nil
				}),
				reply: func(_ context.Context, target incoming, content string) error {
					replies++
					assert.Equal(t, in, target)
					assert.Equal(t, richText("checked"), content)
					return nil
				},
			}
			denied := in
			if denied.group {
				denied.chat = "oc_unlisted"
			} else {
				denied.privateAuthorized = false
			}
			b.turn(ctx, denied)
			require.Zero(t, requests)
			b.turn(ctx, in)
			require.Equal(t, 1, requests)
			require.Equal(t, 1, replies)
			assert.Contains(t, progress, "🔎 查询任务：「"+conversation.ShellJobDisplayName(finished.Name)+"」")
			assert.NotContains(t, progress, finished.Stdout)
			assert.NotContains(t, progress, finished.ID)

			for _, job := range []conversation.ShellJob{finished, running} {
				got, err := store.ReadShellJob(ctx, jobScope, job.ID)
				require.NoError(t, err)
				assert.Equal(t, job, got)
			}
			var pendingID string
			var pendingCount int
			err = reader.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(id), '') FROM shell_jobs
				WHERE chat_id = ? AND thread_id = ? AND generation = ? AND completion_pending = 1`,
				key.ChatID, key.ThreadID, generation).Scan(&pendingCount, &pendingID)
			require.NoError(t, err)
			assert.Equal(t, 1, pendingCount)
			assert.Equal(t, legacy.ID, pendingID)

			read := history.bindShellQuery(ctx, key, scope)
			require.NotNil(t, read)
			require.NoError(t, store.ResetContext(ctx, key))
			_, err = read(ctx, finished.ID)
			assert.ErrorIs(t, err, conversation.ErrShellJobNotFound)
			newJob := seed(conversation.ShellJobScope{Key: key, Generation: generation + 1}, false)
			_, err = read(ctx, newJob.ID)
			assert.ErrorIs(t, err, conversation.ErrShellJobNotFound)
		})
	}
}

func TestFeishuShellQueryUnavailableStorage(t *testing.T) {
	ctx := t.Context()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "history.sqlite3"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	history := NewHistory(store, fixtureConfig, zap.NewNop())
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	key, err := store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	read := history.bindShellQuery(ctx, key, scope)
	require.NotNil(t, read)
	bound := tools.ForTurn(tools.WithFeishuShellQuery(ctx, read), nil)
	require.NotNil(t, bound)

	require.NoError(t, store.Close())
	assert.Nil(t, history.bindShellQuery(ctx, key, scope))
	assert.JSONEq(t, `{"error":"shell job state is unavailable"}`,
		bound.Execute(ctx, "query_shell", `{"id":"ABCDEFGHIJKLMNOPQRSTUVWXYZ"}`).Output)
}
