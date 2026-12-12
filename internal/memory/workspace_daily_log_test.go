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

	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
)

type dailyLogRecord struct {
	Message      string `json:"msg"`
	Operation    string `json:"operation"`
	Stage        string `json:"stage"`
	Outcome      string `json:"outcome"`
	Day          string `json:"day"`
	Decision     string `json:"decision"`
	Error        string `json:"error"`
	Conversation int64  `json:"conversation_id"`
	Epoch        int64  `json:"epoch_id"`
	Base         *int64 `json:"base_through"`
	Before       *int64 `json:"memorized_before"`
	Target       *int64 `json:"target_through"`
	After        *int64 `json:"memorized_after"`
	Excluded     int    `json:"excluded_turns"`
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
		{"publish", "confirm_publication", []string{"select_range:selected", "summarize:started", "summarize:addition_ready", "prepare_checkpoint:saved", "publish_markdown:published", "checkpoint:saved", "select_range:already_current"}},
		{"no change", "model_no_change", []string{"select_range:selected", "summarize:started", "summarize:no_change", "checkpoint:saved"}},
		{"excluded", "no_new_eligible_turns", []string{"select_range:selected", "summarize:skipped_no_new_eligible_turns", "checkpoint:saved"}},
		{"publication conflict", "", []string{"select_range:selected", "summarize:started", "summarize:addition_ready", "prepare_checkpoint:saved", "publish_markdown:failed", "finish:failed"}},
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
			worker, err := Open(dir, "", func(context.Context, string, string) (string, error) {
				calls++
				switch tc.name {
				case "no change":
					return noChange, nil
				case "publication conflict":
					require.NoError(t, os.WriteFile(filepath.Join(dir, "memory", "2026-12-07.md"), []byte("concurrent update"), 0600))
				}
				return "fixture-daily-addition", nil
			}, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, worker.Close()) })
			worker.loc = time.UTC
			err = worker.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day, nil)
			if tc.name == "publication conflict" {
				require.ErrorContains(t, err, "Markdown changed before publication")
			} else {
				require.NoError(t, err)
			}
			if tc.name == "publish" {
				require.NoError(t, worker.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day, nil))
			}
			if tc.name == "excluded" {
				assert.Zero(t, calls)
			} else {
				assert.Equal(t, 1, calls)
			}
			rows := read()
			require.Len(t, rows, len(tc.steps))
			for i, row := range rows {
				assert.Equal(t, scope.ID(), row.Conversation)
				assert.Equal(t, epoch.ID, row.Epoch)
				assert.Equal(t, "extract", row.Operation)
				assert.Equal(t, "2026-12-07", row.Day)
				assert.Equal(t, tc.steps[i], row.Stage+":"+row.Outcome)
				if row.Stage == "checkpoint" {
					assert.Equal(t, tc.decision, row.Decision)
					assert.Equal(t, &first, row.After)
				} else {
					assert.Nil(t, row.After)
				}
				if row.Stage == "publish_markdown" && row.Outcome == "failed" {
					assert.Contains(t, row.Error, "Markdown changed before publication")
				}
			}
			zero := int64(0)
			assert.Equal(t, &zero, rows[0].Base)
			assert.Equal(t, &zero, rows[0].Before)
			assert.Equal(t, &first, rows[0].Target)
			if tc.name == "excluded" {
				assert.Equal(t, 1, rows[1].Excluded)
			}
		})
	}
}

func TestWorkspaceDailyRecoveryFileLog(t *testing.T) {
	for _, phase := range []string{"unprepared", "prepared", "published", "damaged"} {
		t.Run(phase, func(t *testing.T) {
			ctx, read := openDailyLogFixture(t)
			dir := t.TempDir()
			path := filepath.Join(dir, sqlite.Filename)
			store, err := sqlite.Open(ctx, path)
			require.NoError(t, err)
			key := sqlite.Identity{Channel: "feishu", Connector: "fixture", Principal: "owner", ChatKind: "private", Chat: "chat", Thread: "root"}
			scope, err := store.Resolve(ctx, key, nil, allowTestScope)
			require.NoError(t, err)
			day := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			first := finishTestTurn(t, store, scope, sqlite.Input{Body: "fixture-user-message"}, "silent", day)
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			worker, err := Open(dir, "", nil, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, worker.Close()) })
			const date = "2026-12-07"
			if phase != "unprepared" {
				require.NoError(t, store.PrepareDaily(ctx, scope, epoch.ID, 0, first, date))
			}
			mark := workspaceDailyMarker(epoch.ID, first)
			switch phase {
			case "published":
				require.NoError(t, publishWorkspaceBlock(worker.files, date+".md", mark, "", "fixture-daily-addition"))
			case "damaged":
				require.NoError(t, worker.files.WriteFile(date+".md", []byte("fixture-daily-addition\n"+markerLine(mark)), 0600))
			}
			require.NoError(t, store.Close())

			store, err = sqlite.Open(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, store.Close()) })
			scope, err = store.Lookup(ctx, key, allowTestScope)
			require.NoError(t, err)
			epoch, err = store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			err = RecoverWorkspaceDaily(ctx, worker.files, store, scope, epoch)
			if phase == "damaged" {
				require.ErrorContains(t, err, "incomplete or conflicting")
			} else {
				require.NoError(t, err)
			}
			rows := read()
			require.NotEmpty(t, rows)
			for _, row := range rows {
				assert.Equal(t, scope.ID(), row.Conversation)
				assert.Equal(t, epoch.ID, row.Epoch)
				assert.Equal(t, "recover", row.Operation)
				if phase != "unprepared" {
					assert.Equal(t, date, row.Day)
					assert.Equal(t, &first, row.Target)
				}
			}
			switch phase {
			case "unprepared":
				require.Len(t, rows, 1)
				assert.Equal(t, "no_pending_checkpoint", rows[0].Outcome)
			case "damaged":
				require.Len(t, rows, 1)
				assert.Equal(t, "check_marker", rows[0].Stage)
				assert.Equal(t, "failed", rows[0].Outcome)
				assert.Contains(t, rows[0].Error, "incomplete or conflicting")
				assert.Nil(t, rows[0].After)
			case "prepared", "published":
				require.Len(t, rows, 2)
				zero := int64(0)
				assert.Equal(t, "checkpoint", rows[0].Stage)
				assert.Equal(t, "saved", rows[0].Outcome)
				assert.Equal(t, &zero, rows[0].Before)
				if phase == "published" {
					assert.Equal(t, "exact_marker_present", rows[0].Decision)
					assert.Equal(t, &first, rows[0].After)
					assert.Equal(t, "reused_publication", rows[1].Outcome)
				} else {
					assert.Equal(t, "exact_marker_absent", rows[0].Decision)
					assert.Equal(t, &zero, rows[0].After)
					assert.Equal(t, "ready_to_retry", rows[1].Outcome)
				}
			}
		})
	}
}
