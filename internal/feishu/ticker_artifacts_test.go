package feishu

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/artifact"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestFeishuIndependentTimerAttachmentNeedsSavedRequest(t *testing.T) {
	for _, tc := range []struct {
		name                                           string
		request                                        bool
		wrongChat, referenceOnly, revoke, priorAttempt bool
		want                                           []string
	}{
		{name: "saved request", request: true, want: []string{"post", "upload_file", "file"}},
		{name: "timer event alone", want: []string{"post"}},
		{name: "wrong chat", request: true, wrongChat: true, want: []string{"post"}},
		{name: "reference without request", request: true, referenceOnly: true, want: []string{"post"}},
		{name: "prior unknown attempt", request: true, priorAttempt: true, want: []string{"post"}},
		{name: "revoked after request", request: true, revoke: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := fixtureConfig
			cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
			store, channels := storetest.Open(t, t.TempDir())
			event := fixtureEvent(t)
			fixtureGroup(event.Event.Message)
			in, ok := accept(cfg, event)
			require.True(t, ok)
			in.text, in.artifactText = "请把这次生成的报告发回本群", !tc.referenceOnly
			scope := scopeFor(cfg, in)
			mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
			fireHandoffFixture(t, store, mapping)
			wake := tickerWake{mapping: mapping}
			queue := &inbox{}
			l := &lane{}
			if tc.request {
				if tc.wrongChat {
					in.chat = "oc_another"
				}
				l.waiting = []laneWork{{message: in}}
				queue.pending = 1
			}
			queued := queuedTurnContext{Context: ctx, inbox: queue, lane: l, scope: scope}
			workspace := t.TempDir()
			fixtureArtifactPDF(t, workspace, "report.pdf", 1024)
			if tc.priorAttempt {
				require.NoError(t, newArtifactTurn(workspace, nil, scope, in).claimDelivery())
			}
			fixture := new(artifactFixture)
			api := fixture.client(t, scope.ChatID)
			core, logs := observer.New(zap.DebugLevel)
			var noticeKey string
			b := bot{cfg: cfg, storage: channels, registry: tools.New(workspace), logger: zap.New(core), artifactAPI: api,
				reply: func(context.Context, incoming, string) error {
					t.Error("independent turn unexpectedly used the inbound reply path")
					return nil
				},
				timerPost: func(ctx context.Context, chat, id, content string) error {
					noticeKey = id
					return createPost(ctx, api, chat, id, content)
				},
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					work, release, err := dispatchQuestionModel(ctx)
					if err != nil {
						return "", err
					}
					defer release()
					batch, err := conversation.TakeFollowUps(work)
					require.NoError(t, err)
					if tc.request {
						require.Equal(t, []string{in.text}, batch)
					} else {
						require.Empty(t, batch)
					}
					if tc.revoke {
						for i, chat := range cfg.GroupChatIDs {
							if chat == scope.ChatID {
								cfg.GroupChatIDs[i] = "oc_revoked"
							}
						}
					}
					conversation.MarkValidatedFinal(work)
					final := conversation.FilterFinalReply(work, artifactFinal("document", "report.pdf"))
					return artifact.Marker + ` {"kind":"document","path":"work/never-send.txt"} -->` + "\n\n" + final, nil
				}),
			}
			b.timerTurn(queued, wake)
			for _, call := range fixture.calls {
				assert.NotContains(t, call.content, "work/never-send.txt")
			}
			if len(tc.want) == 3 && assert.Len(t, fixture.calls, 3) {
				publish := logs.FilterMessage("Feishu artifact publish request").All()
				require.Len(t, publish, 1)
				fields := publish[0].ContextMap()
				assert.NotContains(t, fields, "source_message_id")
				assert.Positive(t, fields["timer_turn_id"])
				expected := createMessageBody(scope.ChatID, fmt.Sprintf("%s\x00artifact\x00%d", noticeKey, 0), "file", fixture.calls[2].content)
				assert.Equal(t, value(expected.Uuid), fixture.calls[2].uuid)
			}
			if assert.Equal(t, tc.want, fixture.kinds()) && tc.priorAttempt {
				assert.Contains(t, fixture.calls[0].content, "已登记过附件投递尝试")
			}
		})
	}
}
