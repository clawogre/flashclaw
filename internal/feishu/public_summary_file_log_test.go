package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestFeishuPublicSummaryFileLogRequiresMessageID(t *testing.T) {
	for _, id := range []string{"om_fixture_receipt", ""} {
		name := "valid receipt"
		if id == "" {
			name = "missing receipt"
		}
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			ctx := servicelog.WithLogger(t.Context(), daily.Logger())
			b := bot{logger: zap.NewNop(), cards: &progressCards{
				create: func(context.Context, string, string, int, string) (string, error) { return id, nil },
			}}
			modelCtx, _, finish := b.startProgressHistory(ctx, "oc_fixture", "om_source", new(progressHistory), false)
			const body = "synthetic public summary body"
			attempt := servicelog.StartInference(servicelog.WithRequest(ctx), "codex", "model.complete", "fixture", 1, 0)
			ref := attempt.PublicSummary(0)
			ref.Log("provider", "accepted")
			conversation.ReportPublicSummary(modelCtx, body, ref)
			finish(nil)
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			var steps []string
			var segment string
			for _, path := range paths {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.NotContains(t, string(data), body)
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row["msg"] != "public summary" {
						continue
					}
					if len(steps) == 0 {
						segment, _ = row["summary_id"].(string)
					}
					assert.NotEmpty(t, segment)
					assert.Equal(t, segment, row["summary_id"])
					stage, _ := row["stage"].(string)
					outcome, _ := row["outcome"].(string)
					steps = append(steps, stage+":"+outcome)
					if stage == "delivery" {
						assert.Equal(t, "model.complete", row["operation"])
						assert.Equal(t, "send", row["delivery_operation"])
					}
					if outcome == "acknowledged" {
						assert.Equal(t, id, row["message_id"])
					}
				}
			}
			last := "delivery:acknowledged"
			if id == "" {
				last = "delivery:unconfirmed"
			}
			assert.Equal(t, []string{"provider:accepted", "presentation:queued", "delivery:attempted", last}, steps)
		})
	}
}

func TestFeishuPublicSummaryFileLogClosesUnattemptedSegmentsOnFailedPage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	synctest.Test(t, func(t *testing.T) {
		daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
		require.NoError(t, err)
		defer func() { assert.NoError(t, daily.Close()) }()
		ctx := servicelog.WithLogger(t.Context(), daily.Logger())
		attempted := make(chan struct{}, 1)
		b := bot{logger: zap.NewNop(), cards: &progressCards{create: func(context.Context, string, string, int, string) (string, error) {
			select {
			case attempted <- struct{}{}:
			default:
				t.Error("failed page was retried")
			}
			return "", errors.New("synthetic progress rejection")
		}}}
		modelCtx, _, finish := b.startProgressHistory(ctx, "oc_fixture", "om_source", new(progressHistory), false)
		conversation.ReportReasoningSummary(modelCtx, "summary first")
		<-attempted
		synctest.Wait()
		conversation.ReportReasoningSummary(modelCtx, "summary later")
		finish(nil)
	})
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var ids []string
	deliveries := make(map[string][]string)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var metadata struct {
				Msg, Stage, Outcome, Reason string
				ID                          string `json:"summary_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &metadata))
			if metadata.Msg != "public summary" {
				continue
			}
			if metadata.Stage == "presentation" && metadata.Outcome == "queued" {
				ids = append(ids, metadata.ID)
			}
			if metadata.Stage == "delivery" {
				deliveries[metadata.ID] = append(deliveries[metadata.ID], metadata.Outcome+":"+metadata.Reason)
			}
		}
	}
	require.Len(t, ids, 2)
	assert.Equal(t, []string{"attempted:", "unconfirmed:receipt_unavailable"}, deliveries[ids[0]])
	assert.Equal(t, []string{"skipped:page_delivery_failed"}, deliveries[ids[1]])
}

func TestFeishuPublicSummaryFileLogClosesPendingOnCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		cause        error
	}{
		{"turn canceled", "context_ended", context.Canceled},
		{"service stopping", "service_shutdown", conversation.ErrShutdown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			synctest.Test(t, func(t *testing.T) {
				daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
				require.NoError(t, err)
				defer func() { assert.NoError(t, daily.Close()) }()
				ctx, cancel := context.WithCancelCause(servicelog.WithLogger(t.Context(), daily.Logger()))
				defer cancel(nil)
				b := bot{logger: zap.NewNop(), cards: &progressCards{create: func(context.Context, string, string, int, string) (string, error) {
					t.Error("summary should not be sent after cancellation")
					return "", errors.New("unexpected progress send")
				}}}
				modelCtx, _, finish := b.startProgressHistory(ctx, "oc_fixture", "om_source", new(progressHistory), false)
				conversation.ReportPublicSummary(modelCtx, "synthetic queued preview", servicelog.NewPublicSummary(ctx))
				cancel(tc.cause)
				finish(nil)
			})
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			var rows []map[string]any
			for _, path := range paths {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					if line == "" {
						continue
					}
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row["msg"] == "public summary" {
						rows = append(rows, row)
					}
				}
			}
			require.Len(t, rows, 2)
			assert.NotEmpty(t, rows[0]["summary_id"])
			assert.Equal(t, rows[0]["summary_id"], rows[1]["summary_id"])
			assert.Equal(t, "presentation", rows[0]["stage"])
			assert.Equal(t, "queued", rows[0]["outcome"])
			assert.Equal(t, "delivery", rows[1]["stage"])
			assert.Equal(t, "skipped", rows[1]["outcome"])
			assert.Equal(t, tc.reason, rows[1]["reason"])
		})
	}
}

func feishuSummaryDeliveryEvents(t *testing.T, dir string) []map[string]any {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var rows []map[string]any
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "private fixture summary")
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] == "public summary" && row["stage"] == "delivery" {
				assert.NotEmpty(t, row["summary_id"])
				rows = append(rows, row)
			}
		}
	}
	return rows
}

func TestFeishuSummaryFileLogDistinguishesTimerPreflightFromDelivery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	_, channels := storetest.Open(t, t.TempDir())
	owner := feishuScope{AppID: fixtureConfig.AppID, UserOpenID: fixtureConfig.UserOpenID, ChatID: "oc_owner", ChatKind: "p2p"}
	lane := storetest.Bind(t, channels, feishuIdentity(owner), conversation.Key{})
	other := owner
	other.ChatID = "oc_other"
	var creates int
	b := bot{scoped: lane, logger: zap.NewNop(), cards: &progressCards{
		createTimer: func(context.Context, string, string, string) (string, error) {
			creates++
			return "om_card", nil
		},
	}}
	b.cards = b.timerProgressCards(feishuMapping{Key: lane.Key, Scope: other}, "fake-turn")
	modelCtx, _, finish := b.startProgressHistory(ctx, other.ChatID, "fake-turn", new(progressHistory), true)
	conversation.ReportPublicSummary(modelCtx, "private fixture summary", servicelog.NewPublicSummary(ctx))
	finish(nil)
	assert.Zero(t, creates)
	rows := feishuSummaryDeliveryEvents(t, dir)
	require.Len(t, rows, 1)
	assert.Equal(t, "not_attempted", rows[0]["outcome"])
	assert.Equal(t, "timer_scope_unavailable", rows[0]["reason"])
	assert.Equal(t, other.ChatID, rows[0]["expected_chat_id"])
}

func TestFeishuSummaryFileLogRetainsMismatchedReceipt(t *testing.T) {
	for name, mismatch := range map[string]bool{"wrong chat": true, "no response": false} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			ctx := servicelog.WithLogger(t.Context(), daily.Logger())
			var creates int
			api := lark.NewClient("cli_progressfixture", "fixture-secret",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
						return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
					}
					assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
					creates++
					if mismatch {
						return tickerFixtureResponse(`{"code":0,"data":{"message_id":"om_received","chat_id":"oc_other"}}`), nil
					}
					return nil, errors.New("synthetic transport failure")
				})))
			b := bot{logger: zap.NewNop(), cards: newProgressCards(api)}
			modelCtx, _, finish := b.startProgressHistory(ctx, "oc_expected", "om_source", new(progressHistory), false)
			conversation.ReportPublicSummary(modelCtx, "private fixture summary", servicelog.NewPublicSummary(ctx))
			finish(nil)
			assert.Equal(t, 1, creates)
			rows := feishuSummaryDeliveryEvents(t, dir)
			require.Len(t, rows, 2)
			assert.Equal(t, "attempted", rows[0]["outcome"])
			assert.Equal(t, "unconfirmed", rows[1]["outcome"])
			assert.Equal(t, rows[0]["summary_id"], rows[1]["summary_id"])
			assert.Equal(t, "oc_expected", rows[1]["expected_chat_id"])
			if mismatch {
				assert.Equal(t, "receipt_chat_mismatch", rows[1]["reason"])
				assert.Equal(t, "om_received", rows[1]["receipt_message_id"])
				assert.Equal(t, "oc_other", rows[1]["receipt_chat_id"])
			} else {
				assert.Equal(t, "receipt_unavailable", rows[1]["reason"])
				assert.NotContains(t, rows[1], "receipt_message_id")
				assert.NotContains(t, rows[1], "receipt_chat_id")
			}
		})
	}
}

func TestFeishuSummaryEditFileLogRecordsEveryPatch(t *testing.T) {
	for name, retry := range map[string]bool{"first try": false, "rate limited then accepted": true} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			synctest.Test(t, func(t *testing.T) {
				daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
				require.NoError(t, err)
				defer func() { assert.NoError(t, daily.Close()) }()
				ctx := servicelog.WithLogger(t.Context(), daily.Logger())
				created := make(chan struct{}, 1)
				patches := 0
				api := lark.NewClient("cli_summarypatch", "fixture-secret",
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						switch req.URL.Path {
						case "/open-apis/auth/v3/tenant_access_token/internal":
							return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
						case "/open-apis/im/v1/messages":
							select {
							case created <- struct{}{}:
							default:
								t.Error("expected only one card creation")
							}
							return tickerFixtureResponse(`{"code":0,"data":{"message_id":"om_card","chat_id":"oc_fixture"}}`), nil
						default:
							assert.Equal(t, http.MethodPatch, req.Method)
							assert.Equal(t, "/open-apis/im/v1/messages/om_card", req.URL.Path)
							patches++
							resp := tickerFixtureResponse(`{"code":0}`)
							if retry && patches == 1 {
								resp = tickerFixtureResponse(`{"code":230020}`)
								resp.StatusCode = http.StatusTooManyRequests
							}
							return resp, nil
						}
					})))
				b := bot{logger: zap.NewNop(), cards: newProgressCards(api)}
				modelCtx, _, finish := b.startProgressHistory(ctx, "oc_fixture", "om_source", new(progressHistory), false)
				conversation.ReportReasoningSummary(modelCtx, "first synthetic summary")
				<-created
				synctest.Wait()
				conversation.ReportPublicSummary(modelCtx, "private fixture summary", servicelog.NewPublicSummary(ctx))
				finish(nil)
				if retry {
					assert.Equal(t, 2, patches)
				} else {
					assert.Equal(t, 1, patches)
				}
			})
			var results []map[string]any
			var editID any
			for _, row := range feishuSummaryDeliveryEvents(t, dir) {
				if row["delivery_operation"] == "edit" && row["outcome"] == "acknowledged" {
					editID = row["summary_id"]
				}
				if row["delivery_operation"] == "edit_patch" {
					results = append(results, row)
				}
			}
			require.NotEmpty(t, editID)
			if retry {
				require.Len(t, results, 2)
				assert.Equal(t, "rate_limited", results[0]["outcome"])
				assert.EqualValues(t, http.StatusTooManyRequests, results[0]["http_status"])
				assert.EqualValues(t, 230020, results[0]["api_code"])
			} else {
				require.Len(t, results, 1)
			}
			for i, row := range results {
				assert.Equal(t, editID, row["summary_id"])
				assert.Equal(t, "om_card", row["message_id"])
				assert.EqualValues(t, 0, row["page"])
				assert.EqualValues(t, i+1, row["delivery_attempt"])
			}
			assert.Equal(t, "acknowledged", results[len(results)-1]["outcome"])
			assert.EqualValues(t, http.StatusOK, results[len(results)-1]["http_status"])
		})
	}
}
