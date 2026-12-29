package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestFeishuMessageShellQuery(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			store, channels := storetest.Open(t, t.TempDir())
			evt := fixtureEvent(t)
			if kind == "group" {
				fixtureGroup(evt.Event.Message)
			}
			in, ok := accept(fixtureConfig, evt)
			require.True(t, ok)
			scope := scopeFor(fixtureConfig, in)
			session := bindFeishuFixture(t, channels, scope)
			jobs := new(sqlite.ChannelJobs)
			jobs.Bind(session)
			key := session.Key

			const missing = `{"error":"shell job not found in this session"}`
			otherKind := "group"
			if in.group {
				otherKind = "p2p"
			}
			seed := func(jobScope conversation.ShellJobScope, running bool) conversation.ShellJob {
				t.Helper()
				job := conversation.ShellJob{
					ID: generatedid.New(generatedid.Job), Name: "synthetic check",
					State: conversation.ShellExited, ExitCode: new(7),
					Stdout: "fixture stdout", Stderr: "fixture stderr", Truncated: true,
				}
				created, err := jobs.CreateShellJob(ctx, jobScope, job.ID, job.Name)
				require.NoError(t, err)
				require.True(t, created)
				if running {
					job.State, job.ExitCode = conversation.ShellRunning, nil
					require.NoError(t, jobs.SaveShellJob(ctx, jobScope, job))
				} else {
					queued, err := jobs.RecordShellExit(ctx, jobScope, job)
					require.NoError(t, err)
					require.True(t, queued)
				}
				return job
			}

			old := seed(conversation.ShellJobScope{Key: key}, false)
			require.NoError(t, session.History.ResetContext(ctx, key))
			generation, err := jobs.ShellGeneration(ctx, key)
			require.NoError(t, err)
			require.Positive(t, generation)
			jobScope := conversation.ShellJobScope{Key: key, Generation: generation}
			finished := seed(jobScope, false)
			second := finished
			finished.ID = generatedid.New(generatedid.Job)
			created, err := jobs.CreateShellJob(ctx, jobScope, finished.ID, finished.Name)
			require.NoError(t, err)
			require.True(t, created)
			require.NoError(t, jobs.SaveShellJob(ctx, jobScope, finished))
			running := seed(jobScope, true)
			telegramKey := conversation.Key{ChatID: 123}
			jobs.Bind(storetest.Bind(t, channels, storetest.TelegramIdentity(telegramKey), telegramKey))
			telegramScope := conversation.ShellJobScope{Key: telegramKey}
			foreign := []string{old.ID, seed(telegramScope, false).ID}
			for _, other := range []feishuScope{
				{AppID: scope.AppID, UserOpenID: scope.UserOpenID, ChatKind: kind, ChatID: "oc_other"},
				{AppID: "cli_other", UserOpenID: scope.UserOpenID, ChatKind: kind, ChatID: scope.ChatID},
				{AppID: scope.AppID, UserOpenID: "ou_other", ChatKind: kind, ChatID: scope.ChatID},
				{AppID: scope.AppID, UserOpenID: scope.UserOpenID, ChatKind: otherKind, ChatID: scope.ChatID},
			} {
				otherSession := bindFeishuFixture(t, channels, other)
				jobs.Bind(otherSession)
				otherKey := otherSession.Key
				foreign = append(foreign, seed(conversation.ShellJobScope{Key: otherKey}, false).ID)
			}

			badID := generatedid.New(generatedid.Turn)
			var requests, replies int
			var progress string
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
				cards: &progressCards{
					create: func(_ context.Context, _, _ string, _ int, content string) (string, error) {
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
					queryIndex := slices.IndexFunc(defs, func(def tools.Definition) bool { return def.Name == "query_command" })
					require.NotEqual(t, -1, queryIndex)
					assert.NotContains(t, defs[queryIndex].Description, "wait")
					assert.JSONEq(t, `{"type":"object","additionalProperties":false,"required":["id"],"properties":{"id":{"type":"string","pattern":"^(job_[A-Za-z0-9_-]{16}|[A-Z2-7]{26,})$"}}}`, string(defs[queryIndex].Parameters))
					assert.False(t, slices.ContainsFunc(defs, func(def tools.Definition) bool { return def.Name == "exec_command" }))
					assert.JSONEq(t, `{"error":"unknown tool"}`, bound.Execute(modelCtx, "exec_command", `{}`).Output)

					query := func(ctx context.Context, id string) string {
						return bound.Execute(ctx, "query_command", fmt.Sprintf(`{"id":%q}`, id)).Output
					}
					want, err := json.Marshal(finished)
					require.NoError(t, err)
					assert.JSONEq(t, string(want), query(modelCtx, finished.ID))
					secondJSON, err := json.Marshal(second)
					require.NoError(t, err)
					assert.JSONEq(t, string(secondJSON), query(modelCtx, second.ID))
					assert.JSONEq(t, missing, query(modelCtx, badID))
					assert.JSONEq(t, missing, bound.Execute(modelCtx, "query_command", `{}`).Output)
					assert.JSONEq(t, `{"error":"shell job state is unavailable"}`, query(modelCtx, running.ID))
					for _, id := range foreign {
						assert.JSONEq(t, missing, query(modelCtx, id))
					}
					assert.JSONEq(t, missing, query(modelCtx, "ZZZZZZZZZZZZZZZZZZZZZZZZZZ"))
					assert.Contains(t, bound.Execute(modelCtx, "query_command", fmt.Sprintf(`{"id":%q,"scope":{}}`, finished.ID)).Output, "invalid tool arguments")
					canceled, cancel := context.WithCancel(modelCtx)
					cancel()
					assert.JSONEq(t, `{"error":"tool call canceled"}`, query(canceled, finished.ID))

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
			assert.Contains(t, progress, "🔎 查询任务：「"+conversation.ShellJobProgressName(finished.Name)+"」")
			assert.NotContains(t, progress, finished.Stdout)
			assert.Contains(t, progress, "❌ exec\\_command `{}`")
			badQuery := fmt.Sprintf("❌ query\\_command `"+`{"id":%q,"scope":{}}`+"`", finished.ID)
			assert.Contains(t, progress, badQuery)
			assert.Contains(t, progress, fmt.Sprintf("❌ query\\_command `"+`{"id":%q}`+"`", badID))
			assert.Contains(t, progress, "❌ query\\_command `{}`")
			assert.Equal(t, 3, strings.Count(progress, "❌ query\\_command "), "valid IDs must not be marked invalid even when unavailable")
			assert.NotContains(t, strings.ReplaceAll(progress, badQuery, ""), finished.ID)

			for _, job := range []conversation.ShellJob{finished, running} {
				got, err := jobs.ReadShellJob(ctx, jobScope, job.ID)
				require.NoError(t, err)
				assert.Equal(t, job, got)
			}
			native := resolveFixtureScope(t, store, scope)
			pending, err := store.PendingJobExits(ctx, native, generation, 8)
			require.NoError(t, err)
			require.Len(t, pending, 2)
			b.scoped = session
			queryCtx := b.prepareShellQuery(ctx, key, scope)(ctx)
			bound := tools.ForTurn(queryCtx, nil)
			require.NotNil(t, bound)
			require.NoError(t, session.History.ResetContext(ctx, key))
			for _, id := range []string{finished.ID, seed(conversation.ShellJobScope{Key: key, Generation: generation + 1}, false).ID} {
				assert.JSONEq(t, missing, bound.Execute(queryCtx, "query_command", fmt.Sprintf(`{"id":%q}`, id)).Output)
			}

		})
	}
}

func TestFeishuShellQueryUnavailableStorage(t *testing.T) {
	ctx := t.Context()
	_, channels, closeStore := openTestStore(t, t.TempDir())
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	session := bindFeishuFixture(t, channels, scope)
	b := bot{cfg: fixtureConfig, scoped: session, logger: zap.NewNop()}
	queryCtx := b.prepareShellQuery(ctx, session.Key, scope)(ctx)
	bound := tools.ForTurn(queryCtx, nil)
	require.NotNil(t, bound)
	closeStore()
	assert.Nil(t, tools.ForTurn(b.prepareShellQuery(ctx, session.Key, scope)(ctx), nil))
	assert.JSONEq(t, `{"error":"shell job state is unavailable"}`,
		bound.Execute(queryCtx, "query_command", `{"id":"ABCDEFGHIJKLMNOPQRSTUVWXYZ"}`).Output)
}
