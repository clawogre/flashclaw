package conversation

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestCompactionBudgetCanBeExplainedFromFileLog(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int64
	}{
		{name: "normal", budget: 250_000},
		{name: "history below threshold but input takes it above", budget: 180_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(ctx, dir, zap.NewNop(), cancel)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			ctx = servicelog.WithTurn(servicelog.WithLogger(ctx, daily.Logger()), "fixture-turn")
			history := &fakeHistory{}
			previous := Turn{User: strings.Repeat("雪", 160_000), Assistant: "historical answer"}
			history.seed(previous)
			previousID := history.state.LastID
			current := strings.Repeat("雨", 25_000)
			m := summarizingModel{
				modelFunc: func(context.Context, []Message) (string, error) { return "answer", nil },
				summarize: func(context.Context, string) (string, error) { return "short summary", nil },
			}
			s := New(m, history, Key{ChatID: 7})
			s.chatTokenBudget = tc.budget
			_, err = s.Reply(ctx, current)
			require.NoError(t, err)

			raw, err := os.ReadFile(filepath.Join(dir, time.Now().Format("060102")+".log"))
			require.NoError(t, err)
			type row struct {
				Message    string `json:"msg"`
				Turn       string `json:"turn_id"`
				Threshold  int64  `json:"threshold_tokens"`
				History    int64  `json:"history_tokens_checked"`
				Current    int64  `json:"current_input_tokens"`
				Compared   int64  `json:"compared_tokens"`
				Over       bool   `json:"over_budget"`
				Before     int64  `json:"before_history_tokens"`
				After      int64  `json:"after_history_tokens"`
				CompactEnd int64  `json:"compact_through_id"`
				Save       string `json:"save"`
				Trigger    string `json:"trigger"`
				Success    bool   `json:"success"`
			}
			rows := make(map[string][]row)
			for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
				var entry row
				require.NoError(t, json.Unmarshal([]byte(line), &entry))
				require.Equal(t, "fixture-turn", entry.Turn)
				rows[entry.Message] = append(rows[entry.Message], entry)
			}
			checks := rows["active history budget checked"]
			require.NotEmpty(t, checks)
			first := checks[0]
			assert.Equal(t, tc.budget, first.Threshold)
			assert.Equal(t, first.History+first.Current, first.Compared)
			assert.InDelta(t, 160_000, first.History, 100)
			assert.Equal(t, s.historyEstimator().message(current), first.Current)
			if tc.budget == 250_000 {
				assert.LessOrEqual(t, first.Compared, first.Threshold)
				assert.False(t, first.Over)
				assert.Empty(t, rows["history compaction finished"])
				return
			}
			assert.Greater(t, first.Compared, first.Threshold)
			assert.True(t, first.Over)
			require.Len(t, checks, 2)
			assert.False(t, checks[1].Over)
			selected := rows["history compaction summarizing"]
			require.Len(t, selected, 1)
			assert.Equal(t, previousID, selected[0].CompactEnd)
			finished := rows["history compaction finished"]
			require.Len(t, finished, 1)
			assert.Equal(t, "history_budget", finished[0].Trigger)
			assert.Equal(t, "saved", finished[0].Save)
			assert.Equal(t, s.historyEstimator().turn(StoredTurn{Turn: previous}), finished[0].Before)
			assert.Equal(t, s.historyEstimator().summary("short summary"), finished[0].After)
			rebuilt := rows["compaction context rebuild"]
			require.Len(t, rebuilt, 1)
			assert.True(t, rebuilt[0].Success)
		})
	}
}
