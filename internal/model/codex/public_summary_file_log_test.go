package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
)

func TestPublicSummaryFileLogShowsEachDecisionWithoutText(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx := servicelog.WithTurn(servicelog.WithLogger(t.Context(), daily.Logger()), "fixture-summary-turn")
	attempt := servicelog.StartInference(servicelog.WithRequest(ctx), "codex", "reply", "fixture", 1, 0)
	const secret = "synthetic summary text not in file"
	round := summaryRound{attempt: attempt, report: func(string) { t.Error("text-only reporting path used") },
		reportPublic: func(_ string, ref servicelog.PublicSummary) { ref.Log("presentation", "queued") }}
	done := func(item string, index int, text string) {
		data, err := json.Marshal(map[string]any{"item_id": item, "summary_index": index, "text": text})
		require.NoError(t, err)
		round.readDoneEvent("response.reasoning_summary_text.done", string(data))
	}
	done("fixture-A", 0, secret)
	done("fixture-B", 0, secret)
	done("fixture-A", 0, secret)
	done("fixture-A", 1, "\n ")
	done("fixture-A", 2, strings.Repeat("x", maxReasoningSummaryBytes))
	// A nested part not designated as public must not enter the log pipeline.
	round.readDoneEvent("response.reasoning_summary_part.done", `{"item_id":"fixture-item","summary_index":3,"part":{"type":"private","text":"private content"}}`)
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var steps []string
	var request string
	var delivered []string
	for _, path := range paths {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(body), secret)
		assert.NotContains(t, string(body), "private content")
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			var row struct {
				Message string `json:"msg"`
				Stage   string `json:"stage"`
				Outcome string `json:"outcome"`
				Reason  string `json:"reason"`
				ID      string `json:"summary_id"`
				Request string `json:"request_id"`
				Attempt int    `json:"attempt"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row.Message == "model request dispatch" {
				require.True(t, generatedid.Valid(generatedid.Request, row.Request))
				request = row.Request
			}
			if row.Message == "public summary" {
				assert.Equal(t, request, row.Request)
				assert.Equal(t, 1, row.Attempt)
				assert.True(t, generatedid.Valid(generatedid.Summary, row.ID))
				steps = append(steps, row.Stage+":"+row.Outcome+":"+row.Reason)
				if row.Outcome == "accepted" {
					delivered = append(delivered, row.ID)
				}
				if row.Reason == "duplicate" {
					require.Len(t, delivered, 2)
					assert.NotEqual(t, delivered[0], delivered[1])
					assert.Equal(t, delivered[0], row.ID)
				}
				if row.Stage == "presentation" {
					require.NotEmpty(t, delivered)
					assert.Equal(t, delivered[len(delivered)-1], row.ID)
				}
			}
		}
	}
	assert.Equal(t, []string{"provider:received:", "provider:accepted:", "presentation:queued:", "provider:received:",
		"provider:accepted:", "presentation:queued:", "provider:received:",
		"provider:skipped:duplicate", "provider:received:", "provider:skipped:empty", "provider:received:", "provider:skipped:budget_exceeded"}, steps)
}
