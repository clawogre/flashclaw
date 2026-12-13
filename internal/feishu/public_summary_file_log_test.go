package feishu

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
			conversation.ReportReasoningSummary(modelCtx, body)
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
