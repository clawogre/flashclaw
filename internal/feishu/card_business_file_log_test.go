package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

func readCardBusinessEvents(t *testing.T, dir, message string) []map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var rows []map[string]any
	for _, path := range files {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "private synthetic tool detail")
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] == message {
				rows = append(rows, row)
			}
		}
	}
	return rows
}

func TestFeishuQuestionAdmissionFileLogExplainsIgnoredClicks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	qs := newQuestions(fixtureConfig, nil, nil, zap.NewNop())
	card := testQuestionCard{chat: "oc_fixture", id: "om_card"}
	scope := feishuScope{AppID: fixtureConfig.AppID, UserOpenID: fixtureConfig.UserOpenID, ChatKind: "p2p", ChatID: card.chat}
	question := &question{id: "question-fixture", message: card.id, scope: scope, revision: 1,
		spec: tools.TelegramQuestion{Mode: tools.QuestionSingle, Options: []tools.QuestionOption{{Text: "first"}, {Text: "second"}}}}
	qs.active[scope.ChatID] = question
	// A held lane makes admission deterministic without running a worker.
	l := &lane{held: true, arrived: make(chan struct{}, 1)}
	ib := &inbox{cfg: fixtureConfig, ctx: ctx, lanes: map[feishuScope]*lane{scope: l}}
	click := func(eventID, revision string) bool {
		event := actionEvent(card, map[string]any{"question": question.id, "revision": revision, "choice": "1"})
		event.EventV2Base.Header.EventID = eventID
		return qs.accept(t.Context(), ib, event)
	}
	assert.False(t, click("stale", "0"))
	ib.pending = maxPending
	assert.False(t, click("full", "1"))
	ib.pending = 0
	assert.True(t, click("accepted", "1"))
	assert.False(t, click("pending", "1"))
	require.Len(t, l.waiting, 1)
	assert.Same(t, question, l.waiting[0].message.questionClick.question)
	want := []string{"stale:ignored:stale_revision", "full:ignored:queue_full", "accepted:queued:", "pending:ignored:click_pending"}
	rows := readCardBusinessEvents(t, dir, "Feishu question click admission")
	require.Len(t, rows, len(want))
	for i, row := range rows {
		assert.Equal(t, want[i], strings.Join([]string{row["event_id"].(string), row["outcome"].(string), row["reason"].(string)}, ":"))
		assert.Equal(t, question.id, row["question_id"])
		assert.Equal(t, card.id, row["message_id"])
		assert.Equal(t, card.chat, row["chat_id"])
	}
}

func TestFeishuProgressCardFileLogWithoutSummary(t *testing.T) {
	for name, receipt := range map[string]bool{"confirmed edit": true, "missing edit receipt": false} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			synctest.Test(t, func(t *testing.T) {
				daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
				require.NoError(t, err)
				defer func() { assert.NoError(t, daily.Close()) }()
				ctx := servicelog.WithLogger(t.Context(), daily.Logger())
				created := make(chan struct{}, 1)
				api := lark.NewClient("cli_cardfixture", "synthetic", lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						switch req.URL.Path {
						case "/open-apis/auth/v3/tenant_access_token/internal":
							return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
						case "/open-apis/im/v1/messages":
							assert.Equal(t, http.MethodPost, req.Method)
							created <- struct{}{}
							return tickerFixtureResponse(`{"code":0,"data":{"message_id":"om_card","chat_id":"oc_fixture"}}`), nil
						default:
							assert.Equal(t, http.MethodPatch, req.Method)
							assert.Equal(t, "/open-apis/im/v1/messages/om_card", req.URL.Path)
							if receipt {
								return tickerFixtureResponse(`{"code":0}`), nil
							}
							return tickerFixtureResponse(`{}`), nil
						}
					})))
				b := bot{logger: zap.NewNop(), cards: newProgressCards(api)}
				history := new(progressHistory)
				_, _, finish := b.startProgressHistory(ctx, "oc_fixture", "om_source", history, false)
				history.append(time.Now(), turnprogress.ToolRoundTextLine("first private synthetic tool detail"), false)
				<-created
				synctest.Wait()
				history.append(time.Now(), turnprogress.ToolRoundTextLine("second private synthetic tool detail"), false)
				finish(nil)
			})
			rows := readCardBusinessEvents(t, dir, "Feishu progress card delivery")
			require.Len(t, rows, 5)
			assert.Equal(t, "send", rows[0]["delivery_operation"])
			assert.Equal(t, "attempted", rows[0]["outcome"])
			assert.Equal(t, "send", rows[1]["delivery_operation"])
			assert.Equal(t, "acknowledged", rows[1]["outcome"])
			assert.Equal(t, "edit", rows[2]["delivery_operation"])
			assert.Equal(t, "attempted", rows[2]["outcome"])
			assert.Equal(t, "edit_patch", rows[3]["delivery_operation"])
			assert.Equal(t, "edit", rows[4]["delivery_operation"])
			if receipt {
				assert.Equal(t, "acknowledged", rows[3]["outcome"])
				assert.Equal(t, "acknowledged", rows[4]["outcome"])
			} else {
				assert.Equal(t, "unconfirmed", rows[3]["outcome"])
				assert.Equal(t, "unconfirmed", rows[4]["outcome"])
				assert.Equal(t, "receipt_unavailable", rows[4]["reason"])
			}
			for _, row := range rows[1:] {
				assert.Equal(t, "om_card", row["message_id"])
				assert.Equal(t, "oc_fixture", row["expected_chat_id"])
				assert.Equal(t, "om_source", row["source_message_id"])
			}
		})
	}
}
