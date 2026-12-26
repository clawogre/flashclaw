package feishu

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/artifact"
	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestFeishuRestartDeliversOriginalArtifact(t *testing.T) {
	for _, tc := range []struct {
		name, later, followUp         string
		reset, tried, unrelatedOrigin bool
		reviewed                      bool
	}{
		{name: "original task"},
		{name: "unrelated saved message", later: "现在是什么版本？", reviewed: true},
		{name: "continue with same reviewed snapshot", later: "现在是什么版本？", reviewed: true, followUp: "请继续把报告发到这里"},
		{name: "processed explicit continuation", followUp: "请继续把报告发到这里"},
		{name: "processed hold", followUp: "先别发"},
		{name: "explicit continuation cannot replay unknown receipt", followUp: "请继续把报告发到这里", tried: true},
		{name: "later hold", later: "先别发"},
		{name: "later recipient change", later: "发给别的聊天"},
		{name: "reset", reset: true},
		{name: "unknown receipt", tried: true},
		{name: "no native source", unrelatedOrigin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, channels := storetest.Open(t, t.TempDir())
			const chat = "oc_fixture"
			mapping := seedShellRecoveryMapping(t, store, chat, false)
			registry := tools.New(t.TempDir())
			_, dir := fixtureArtifactTurn(t, registry.Workspace(), incoming{chat: chat})
			fixtureArtifactPDF(t, registry.Workspace(), filepath.Join(dir, "report.pdf"), 1024)
			api := new(artifactFixture)
			wantContext := !tc.reset && !tc.unrelatedOrigin
			modelCalls := 0
			var q *inbox
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), registry: registry, artifactAPI: api.client(t, chat),
				timerPost: func(_ context.Context, recipient, key, reply string) error {
					assert.Equal(t, chat, recipient)
					assert.True(t, strings.HasPrefix(key, "restart:"))
					assert.NotContains(t, reply, artifact.Marker)
					return nil
				},
				model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
					modelCalls++
					last := messages[len(messages)-1]
					assert.Equal(t, "system", last.Role)
					assert.Equal(t, conversation.ActiveRestartEvent(ctx), last.Content)
					var prior conversation.Message
					if len(messages) > 1 {
						prior = messages[len(messages)-2]
					}
					assert.Equal(t, wantContext, strings.Contains(prior.Content, "Original texts (JSON):"))
					_, control, hasReview := strings.Cut(prior.Content, "\n<!-- flashclaw:delivery-review ")
					assert.Equal(t, tc.later != "" && wantContext, hasReview)
					if wantContext {
						assert.Equal(t, "user", prior.Role)
					}
					if tc.followUp != "" {
						q.mu.Lock()
						q.enqueue(mapping.Scope, laneWork{message: incoming{chat: chat, id: "om_fresh", text: tc.followUp, artifactText: true, privateAuthorized: true}})
						q.mu.Unlock()
						batch, err := conversationtest.TakeFollowUpTexts(ctx)
						require.NoError(t, err)
						require.Equal(t, []string{tc.followUp}, batch)
					}
					conversation.MarkValidatedFinal(ctx)
					if tc.followUp == "先别发" {
						return conversation.FilterFinalReply(ctx, "收到，先不发。"), nil
					}
					text := artifactFinalText("报告已就绪", "document", "work/report.pdf")
					if tc.reviewed {
						text = "<!-- flashclaw:delivery-review " + control + "\n" + text
					}
					return conversation.FilterFinalReply(ctx, text), nil
				}),
			}
			identity := feishuIdentity(mapping.Scope)
			bound, err := channels.BindExisting(ctx, identity, mapping.Key, nil, b.authorizeIdentity)
			require.NoError(t, err)
			initial := conversation.UserInput{Text: "制作报告"}
			if !tc.unrelatedOrigin {
				initial.Authored = &conversation.AuthoredInput{MessageID: "om_request", Text: initial.Text}
			}
			origin, err := bound.History.BeginUserTurn(ctx, bound.Key, initial, "")
			require.NoError(t, err)
			marker := channels.RestartRecovery(identity, b.authorizeIdentity)
			require.NoError(t, marker.Save(ctx, conversation.RecoveryProgress{InterruptedTurnRowID: origin}))
			// A stopped model finalizes its interrupted row before the next turn.
			require.NoError(t, bound.History.FinalizeUnfinishedEpochTurn(ctx, bound.Key, origin))
			if tc.reset {
				require.NoError(t, bound.History.ResetContext(ctx, bound.Key))
			}
			if tc.later != "" {
				row, err := bound.History.BeginUserTurn(ctx, bound.Key, conversation.UserInput{Text: tc.later,
					Authored: &conversation.AuthoredInput{MessageID: "om_later", Text: tc.later}}, "")
				require.NoError(t, err)
				require.NoError(t, bound.History.FinishTurn(ctx, bound.Key, row, "收到"))
			}
			require.NoError(t, bound.Close())
			if tc.tried {
				turn := newArtifactTurn(registry.Workspace(), nil, mapping.Scope, incoming{})
				turn.observeSource("om_request")
				require.NoError(t, turn.claimDelivery())
			}
			var closeInbox func()
			q, closeInbox = b.startInbox(ctx)
			defer closeInbox()
			b.loadRestartWork(ctx, q)
			q.workers.Wait()
			assert.Equal(t, 1, modelCalls, "the claimed restart must actually resume")
			if wantContext && (tc.later == "" || tc.reviewed) && !tc.tried && tc.followUp != "先别发" {
				assert.Contains(t, api.kinds(), "upload_file")
				assert.Contains(t, api.kinds(), "file")
				assert.Equal(t, []int64{1024}, api.uploadSizes)
			} else {
				assert.Empty(t, api.calls)
			}
		})
	}
}
