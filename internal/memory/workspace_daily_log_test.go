package memory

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

	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/viking/vikingtest"
)

type dailyLogRecord struct {
	Message      string `json:"msg"`
	Operation    string `json:"operation"`
	Stage        string `json:"stage"`
	Outcome      string `json:"outcome"`
	Day          string `json:"day"`
	Batch        string `json:"import_batch_id"`
	Decision     string `json:"decision"`
	Error        string `json:"error"`
	Conversation int64  `json:"conversation_id"`
	Epoch        int64  `json:"epoch_id"`
	Base         *int64 `json:"base_through"`
	Before       *int64 `json:"memorized_before"`
	Target       *int64 `json:"target_through"`
	After        *int64 `json:"memorized_after"`
	FailedStep   string `json:"failed_step"`
	Included     *int   `json:"included_turns"`
	Excluded     *int   `json:"excluded_turns"`
}

func openDailyLogFixture(t *testing.T) (context.Context, func() []dailyLogRecord) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "log")
	file, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, file.Close()) })
	return servicelog.WithLogger(t.Context(), file.Logger()), func() []dailyLogRecord {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
		require.NoError(t, err)
		require.Len(t, paths, 1)
		content, err := os.ReadFile(paths[0])
		require.NoError(t, err)
		assert.NotContains(t, string(content), "fixture-user-message")
		assert.NotContains(t, string(content), "fixture-daily-addition")
		var rows []dailyLogRecord
		for line := range strings.SplitSeq(strings.TrimSpace(string(content)), "\n") {
			var row dailyLogRecord
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row.Message == "workspace daily memory" {
				rows = append(rows, row)
			}
		}
		return rows
	}
}

func TestWorkspaceExtractionFileLog(t *testing.T) {
	for _, tc := range []struct {
		name, decision string
		steps          []string
	}{
		{"publish", "all_entries_stored", []string{"select_range:selected", "select_turns:completed", "summarize:started", "summarize:addition_ready", "publish_entry:stored", "checkpoint:saved", "select_range:already_current"}},
		{"no change", "model_no_change", []string{"select_range:selected", "select_turns:completed", "summarize:started", "summarize:no_change", "checkpoint:saved"}},
		{"excluded", "no_new_eligible_turns", []string{"select_range:selected", "select_turns:completed", "summarize:skipped_no_new_eligible_turns", "checkpoint:saved"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, read := openDailyLogFixture(t)
			dir, store, _, scope := openTestWorkspace(t, "telegram")
			day := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			first, err := store.StartTurn(ctx, scope, sqlite.Input{Body: "fixture-user-message"}, tc.name == "excluded", day)
			require.NoError(t, err)
			require.NoError(t, store.FinishTurn(ctx, scope, first, "silent", nil, day))
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			var calls int
			worker, err := Open(dir, new(vikingtest.Entries), nil, func(context.Context, sqlite.Scope, string, []string) (string, error) {
				calls++
				switch tc.name {
				case "no change":
					return `[]`, nil

				}
				return `[{"type":"事实","title":"fixture-daily-addition","body":"","refs":[]}]`, nil
			}, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, worker.Close()) })
			worker.loc = time.UTC
			err = worker.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day)
			require.NoError(t, err)
			if tc.name == "publish" {
				require.NoError(t, worker.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day))
			}
			if tc.name == "excluded" {
				assert.Zero(t, calls)
			} else {
				assert.Equal(t, 1, calls)
			}
			rows := read()
			var batch string
			require.Len(t, rows, len(tc.steps))
			for i, row := range rows {
				assert.Equal(t, scope.ID(), row.Conversation)
				assert.Equal(t, epoch.ID, row.Epoch)
				assert.Equal(t, "extract", row.Operation)
				assert.Equal(t, "2026-12-07", row.Day)
				assert.Equal(t, tc.steps[i], row.Stage+":"+row.Outcome)
				if row.Stage == "publish_entry" {
					batch = row.Batch
					require.True(t, generatedid.Valid(generatedid.ImportBatch, batch))
				}
				if row.Stage == "checkpoint" && tc.name == "publish" {
					require.Equal(t, batch, row.Batch)
				}
				if row.Stage == "checkpoint" {
					assert.Equal(t, tc.decision, row.Decision)
					assert.Equal(t, &first, row.After)
				} else {
					assert.Nil(t, row.After)
				}

			}
			zero := int64(0)
			assert.Equal(t, &zero, rows[0].Base)
			assert.Equal(t, &zero, rows[0].Before)
			assert.Equal(t, &first, rows[0].Target)
			included, excluded := 1, 0
			if tc.name == "excluded" {
				included, excluded = 0, 1
			}
			assert.Equal(t, &included, rows[1].Included)
			assert.Equal(t, &excluded, rows[1].Excluded)
		})
	}
}
