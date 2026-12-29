package feishu

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestFeishuShellCompletionQueriesOnlyItsAuthorizedGeneration(t *testing.T) {
	for _, state := range []string{"authorized", "revoked", "reset generation"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			store, channels := storetest.Open(t, t.TempDir())
			mapping := seedShellRecoveryMapping(t, store, "oc_group", true)
			other := seedShellRecoveryMapping(t, store, "oc_another", false)
			job := generatedid.New(generatedid.Job)
			foreign := generatedid.New(generatedid.Job)
			seedNamedFeishuShell(t, store, mapping, job, "owned fixture", 17)
			seedNamedFeishuShell(t, store, other, foreign, "foreign fixture", 4)
			history := fixtureText(t, store, mapping)
			cfg := fixtureConfig
			cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
			modelCalls := 0
			base := tools.New(t.TempDir())
			b := bot{cfg: cfg, storage: channels, logger: zap.NewNop(), registry: base,
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					modelCalls++
					bound := tools.ForTurn(ctx, base)
					if !assert.NotNil(t, bound) {
						return "fixture", nil
					}
					var names []string
					for _, def := range bound.Definitions() {
						names = append(names, def.Name)
					}
					assert.ElementsMatch(t, []string{"do_nothing", "manage_ticker", "query_command", "read_file", "write_file"}, names)
					query := func(id string) map[string]any {
						args, _ := json.Marshal(map[string]string{"id": id})
						out := bound.Execute(ctx, "query_command", string(args))
						var result map[string]any
						assert.NoError(t, json.Unmarshal([]byte(out.Output), &result))
						return result
					}
					assert.Contains(t, query(foreign), "error")
					switch state {
					case "authorized":
						result := query(job)
						assert.Equal(t, job, result["id"])
						assert.Equal(t, "exited", result["state"])
						assert.EqualValues(t, 17, result["exit_code"])
					case "revoked":
						for i, chat := range cfg.GroupChatIDs {
							if chat == mapping.Scope.ChatID {
								cfg.GroupChatIDs[i] = "oc_revoked"
							}
						}
						assert.Contains(t, query(job), "error")
					case "reset generation":
						assert.NoError(t, history.ResetContext(ctx, mapping.Key))
						assert.Contains(t, query(job), "error")
					}
					out := bound.Execute(ctx, "do_nothing", `{"reason":"query checked"}`)
					assert.NotNil(t, out.Terminal)
					return "", nil
				}), shellPost: func(context.Context, string, string, string) error {
					t.Error("silent completion posted a reply")
					return nil
				},
			}
			b.shellCompletionTurn(ctx, mapping)
			assert.Equal(t, 1, modelCalls)
		})
	}
}
