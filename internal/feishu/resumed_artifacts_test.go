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
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestFeishuIndependentShellCompletionDeliversOriginalArtifact(t *testing.T) {
	for _, tc := range []struct {
		name, newer                     string
		referenceOnly, platformOnly     bool
		alreadyTried, reviewedUnrelated bool
		originFollowUp                  string
		incompleteOrigin                bool
	}{
		{name: "original authorized job"},
		{name: "reference beside original request does not withdraw it", originFollowUp: "> 先别发（引用）"},
		{name: "original turn long native hold", originFollowUp: strings.Repeat("补充 ", 3000) + "先别发。", incompleteOrigin: true},
		{name: "unrelated completed message", newer: "现在是什么版本？", reviewedUnrelated: true},
		{name: "unknown receipt despite reviewed unrelated message", newer: "现在是什么版本？", reviewedUnrelated: true, alreadyTried: true},
		{name: "later hold", newer: "先别发"},
		{name: "later path only", newer: "只给路径，不要附件"},
		{name: "oversized user correction without bounded provenance", newer: strings.Repeat("补充 ", 3000) + "只要路径，不要附件"},
		{name: "shell event is not user input", platformOnly: true},
		{name: "later recipient", newer: "发给另一个聊天，不要发这里"},
		{name: "reference only", referenceOnly: true},
		{name: "prior unconfirmed attempt", alreadyTried: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, channels := storetest.Open(t, t.TempDir())
			const chat = "oc_fixture"
			mapping := seedShellRecoveryMapping(t, store, chat, false)
			api := new(artifactFixture)
			registry := tools.New(t.TempDir())
			_, dir := fixtureArtifactTurn(t, registry.Workspace(), incoming{chat: chat})
			name := filepath.Join(dir, "report.pdf")
			fixtureArtifactPDF(t, registry.Workspace(), name, 1024)
			var status []string
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), artifactAPI: api.client(t, chat), registry: registry,
				shellPost: func(_ context.Context, recipient, _, content string) error {
					assert.Equal(t, chat, recipient)
					assert.NotContains(t, content, artifact.Marker)
					assert.NotContains(t, content, "flashclaw:delivery-review")
					assert.NotContains(t, content, "work/never-send.txt")
					status = append(status, content)
					return nil
				}}
			dest, err := channels.BindExisting(ctx, feishuIdentity(mapping.Scope), mapping.Key, nil, b.authorizeIdentity)
			require.NoError(t, err)
			defer func() { assert.NoError(t, dest.Close()) }()
			b.scoped = dest
			generation, err := dest.History.ShellGeneration(ctx, mapping.Key)
			require.NoError(t, err)
			scope := conversation.ShellJobScope{Key: mapping.Key, Generation: generation}
			jobs := new(sqlite.ChannelJobs)
			jobs.Bind(dest)
			jobID := generatedid.New(generatedid.Job)
			initial := conversation.UserInput{Text: "制作 PDF 报告"}
			if !tc.referenceOnly {
				initial.Authored = &conversation.AuthoredInput{MessageID: "om_request", Text: initial.Text}
			}
			session := conversation.New(modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				created, err := jobs.CreateShellJob(ctx, scope, jobID, "PDF fixture")
				require.NoError(t, err)
				require.True(t, created)
				if tc.originFollowUp != "" {
					row := conversation.PersistedToolTurn(ctx, mapping.Key)
					require.Positive(t, row)
					in := conversation.UserInput{Text: tc.originFollowUp}
					if tc.incompleteOrigin {
						in.Authored = &conversation.AuthoredInput{MessageID: "om_appended", Text: tc.originFollowUp}
					}
					require.NoError(t, dest.History.AddUserInputs(ctx, mapping.Key, row, []conversation.UserInput{in}))
				}
				return "正在制作", nil
			}), dest.History, mapping.Key)
			_, err = session.ReplyWithInput(ctx, initial)
			require.NoError(t, err)
			if tc.newer != "" {
				later, err := dest.History.BeginUserTurn(ctx, mapping.Key, conversation.UserInput{Text: tc.newer,
					Authored: &conversation.AuthoredInput{MessageID: "om_later", Text: tc.newer}}, "")
				require.NoError(t, err)
				require.NoError(t, dest.History.FinishTurn(ctx, mapping.Key, later, "收到"))
			}
			if tc.platformOnly {
				earlierJobID := generatedid.New(generatedid.Job)
				created, err := jobs.CreateShellJob(ctx, scope, earlierJobID, "independent fixture")
				require.NoError(t, err)
				require.True(t, created)
				require.NoError(t, jobs.SaveShellJob(ctx, scope, conversation.ShellJob{ID: earlierJobID, State: conversation.ShellExited, ExitCode: new(0)}))
				row, events, err := dest.History.ClaimShellExits(ctx, scope, 0, 1)
				require.NoError(t, err)
				require.Len(t, events, 1)
				require.NoError(t, dest.History.FinishTurn(ctx, mapping.Key, row, "平台事件已处理"))
			}
			if tc.alreadyTried {
				turn := newArtifactTurn(registry.Workspace(), nil, mapping.Scope, incoming{})
				turn.observeSource("om_request")
				require.NoError(t, turn.claimDelivery())
			}
			require.NoError(t, jobs.SaveShellJob(ctx, scope, conversation.ShellJob{ID: jobID, State: conversation.ShellExited, ExitCode: new(0)}))
			row, events, err := dest.History.ClaimShellExits(ctx, scope, 0, 1)
			require.NoError(t, err)
			require.Len(t, events, 1)
			completion := conversation.New(modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				last := messages[len(messages)-1].Content
				bounded := len(tc.newer) <= 8<<10
				assert.Equal(t, !tc.referenceOnly && bounded && !tc.incompleteOrigin, strings.Contains(last, "Original texts (JSON):"))
				_, control, hasReview := strings.Cut(last, "\n<!-- flashclaw:delivery-review ")
				assert.Equal(t, tc.newer != "" && bounded, hasReview)
				if hasReview {
					assert.Contains(t, last, tc.newer)
				}
				conversation.MarkValidatedFinal(ctx)
				text := "报告已准备好\n\n" + artifact.Marker + ` {"kind":"document","path":"work/report.pdf"} -->`
				if tc.reviewedUnrelated {
					text = "<!-- flashclaw:delivery-review " + control + "\n" + text
				}
				final := conversation.FilterFinalReply(ctx, text)
				return artifact.Marker + ` {"kind":"document","path":"work/never-send.txt"} -->` + "\n\n" + final, nil
			}), dest.History, mapping.Key)
			require.NoError(t, b.replyToClaimedShellCompletion(ctx, mapping, completion, row, events[0], generation, "turn-fixture", nil))
			if !tc.referenceOnly && (tc.newer == "" || tc.reviewedUnrelated) && !tc.alreadyTried && !tc.incompleteOrigin {
				assert.Contains(t, api.kinds(), "upload_file", "visible fallback: %v", status)
				assert.Contains(t, api.kinds(), "file")
				assert.Equal(t, []int64{1024}, api.uploadSizes)
			} else {
				assert.Empty(t, api.calls)
				require.NotEmpty(t, status)
			}
		})
	}
}
