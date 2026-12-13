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
)

func TestQuestionMessagesUseSeparateDeadlines(t *testing.T) {
	const latency = 2 * time.Second
	for _, tc := range []struct {
		name       string
		cancelPost bool
		turnLimit  time.Duration
	}{
		{name: "each request gets its own budget"},
		{name: "turn deadline interrupts the card", turnLimit: 3 * time.Second},
		{name: "turn cancellation before the card", cancelPost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.turnLimit != 0 {
					var cancelLimit context.CancelFunc
					ctx, cancelLimit = context.WithTimeout(ctx, tc.turnLimit)
					defer cancelLimit()
				}
				start := time.Now()
				var sent []string
				id, err := sendQuestionMessages(ctx, "oc_private", "om_src", "key", "body", "buttons",
					func(req context.Context, key, kind, content string) (string, string, error) {
						sent = append(sent, kind)
						select {
						case <-time.After(latency):
						case <-req.Done():
							return "", "", req.Err()
						}
						if kind == "post" {
							assert.Equal(t, "key:post", key)
							assert.Equal(t, "body", content)
							if tc.cancelPost {
								cancel()
							}
							return "om_body", "oc_private", nil
						}
						assert.Equal(t, "key", key)
						assert.Equal(t, "buttons", content)
						return "om_card", "oc_private", nil
					})
				switch {
				case tc.cancelPost:
					require.Error(t, err)
					assert.Empty(t, id)
					assert.Equal(t, []string{"post"}, sent)
				case tc.turnLimit != 0:
					require.Error(t, err)
					assert.Empty(t, id)
					assert.Equal(t, tc.turnLimit, time.Since(start))
					assert.Equal(t, []string{"post", "interactive"}, sent)
				default:
					require.NoError(t, err)
					assert.Equal(t, "om_card", id)
					assert.Equal(t, 2*latency, time.Since(start))
					assert.Equal(t, []string{"post", "interactive"}, sent)
				}
			})
		})
	}
}

func TestQuestionFileLogDistinguishesPartialFeishuDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, reason, id, chat string
		cancel, timeout                 bool
	}{
		{name: "wrong target", outcome: "unconfirmed", reason: "receipt_chat_mismatch", id: "om_card", chat: "oc_other"},
		{name: "canceled before card", outcome: "not_attempted", reason: "context_ended", cancel: true},
		{name: "card requested but timed out", outcome: "unconfirmed", reason: "receipt_unavailable", timeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, daily.Close()) })
			ctx := servicelog.WithLogger(t.Context(), daily.Logger())
			qs := newQuestions(fixtureConfig, nil, nil, zap.NewNop())
			var sent []string
			err = qs.askCard(ctx, feishuScope{ChatID: "oc_expected"}, tools.TelegramQuestion{Text: "private fixture question"},
				func(ctx context.Context, post, card string) (string, error) {
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					return sendQuestionMessages(ctx, "oc_expected", "om_source", "key", post, card,
						func(_ context.Context, _, kind, _ string) (string, string, error) {
							sent = append(sent, kind)
							if kind == "post" {
								if tc.cancel {
									cancel()
								}
								return "om_post", "oc_expected", nil
							}
							if tc.timeout {
								return "", "", context.DeadlineExceeded
							}
							return "om_card", "oc_other", nil
						})
				})
			require.ErrorContains(t, err, "card has no confirmed receipt")
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			var receipts []map[string]any
			var questionID any
			for _, path := range paths {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.NotContains(t, string(data), "private fixture question")
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					if line == "" {
						continue
					}
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row["msg"] == "Feishu question message receipt" {
						receipts = append(receipts, row)
					} else if row["msg"] == "Feishu question card" && row["outcome"] == "attempted" {
						questionID = row["question_id"]
					}
				}
			}
			require.NotEmpty(t, questionID)
			require.Len(t, receipts, 2)
			for _, row := range receipts {
				assert.Equal(t, questionID, row["question_id"])
				assert.Equal(t, "oc_expected", row["expected_chat_id"])
			}
			assert.Equal(t, "post", receipts[0]["delivery_operation"])
			assert.Equal(t, "acknowledged", receipts[0]["outcome"])
			assert.Equal(t, "om_post", receipts[0]["message_id"])
			assert.Equal(t, "oc_expected", receipts[0]["receipt_chat_id"])
			assert.Equal(t, true, receipts[0]["attempted"])
			assert.Equal(t, "interactive", receipts[1]["delivery_operation"])
			assert.Equal(t, tc.outcome, receipts[1]["outcome"])
			assert.Equal(t, tc.reason, receipts[1]["reason"])
			assert.Equal(t, !tc.cancel, receipts[1]["attempted"])
			if tc.cancel {
				assert.Equal(t, []string{"post"}, sent)
			} else {
				assert.Equal(t, []string{"post", "interactive"}, sent)
			}
			assert.Equal(t, tc.id, receipts[1]["message_id"])
			assert.Equal(t, tc.chat, receipts[1]["receipt_chat_id"])
		})
	}
}

func TestFeishuQuestionEditFileLogRecordsEveryPatch(t *testing.T) {
	for name, retry := range map[string]bool{"first try": false, "rate limited then accepted": true} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			synctest.Test(t, func(t *testing.T) {
				daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
				require.NoError(t, err)
				defer func() { assert.NoError(t, daily.Close()) }()
				ctx := servicelog.WithLogger(t.Context(), daily.Logger())
				patches := 0
				api := lark.NewClient("cli_questionpatch", "fixture-secret",
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
							return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
						}
						assert.Equal(t, http.MethodPatch, req.Method)
						assert.Equal(t, "/open-apis/im/v1/messages/om_card", req.URL.Path)
						patches++
						resp := tickerFixtureResponse(`{"code":0}`)
						if retry && patches == 1 {
							resp = tickerFixtureResponse(`{"code":230020}`)
							resp.StatusCode = http.StatusTooManyRequests
						}
						return resp, nil
					})))
				qs := &questions{update: func(ctx context.Context, id, content string) error { return updateCard(ctx, api, id, content) }}
				q := &question{id: "fixture-question", message: "om_card", scope: feishuScope{ChatID: "oc_fixture"}}
				require.NoError(t, qs.edit(ctx, q, "private fixture edit"))
				if retry {
					assert.Equal(t, 2, patches)
				} else {
					assert.Equal(t, 1, patches)
				}
			})
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			var results []map[string]any
			for _, path := range paths {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.NotContains(t, string(data), "private fixture edit")
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					if line == "" {
						continue
					}
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row["msg"] == "Feishu question card" && row["operation"] == "edit_patch" {
						results = append(results, row)
					}
				}
			}
			if retry {
				require.Len(t, results, 2)
				assert.Equal(t, "rate_limited", results[0]["outcome"])
				assert.EqualValues(t, http.StatusTooManyRequests, results[0]["http_status"])
				assert.EqualValues(t, 230020, results[0]["api_code"])
			} else {
				require.Len(t, results, 1)
			}
			for i, row := range results {
				assert.Equal(t, "fixture-question", row["question_id"])
				assert.Equal(t, "om_card", row["message_id"])
				assert.EqualValues(t, i+1, row["delivery_attempt"])
			}
			assert.Equal(t, "acknowledged", results[len(results)-1]["outcome"])
			assert.EqualValues(t, http.StatusOK, results[len(results)-1]["http_status"])
		})
	}
}
