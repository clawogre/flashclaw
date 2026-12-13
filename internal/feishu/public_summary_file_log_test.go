package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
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
	assert.Equal(t, []string{"attempted:", "unconfirmed:"}, deliveries[ids[0]])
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
