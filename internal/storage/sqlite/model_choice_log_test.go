package sqlite

import (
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

func TestModelChoiceFileLogShowsCommittedRefAndSaveFailure(t *testing.T) {
	store, _ := fixtureStore(t)
	ctx := t.Context()
	scope := fixtureScope(t, store, "telegram", "topic:7")
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx = conversation.WithModelChoiceDefault(servicelog.WithLogger(ctx, daily.Logger()), "fixture/default")
	require.NoError(t, store.SetModel(ctx, scope, new("fixture/A"), "default"))
	require.NoError(t, store.SetModel(ctx, scope, new("fixture/B"), "default"))
	_, err = store.db.ExecContext(ctx, `CREATE TRIGGER reject_model BEFORE UPDATE OF model_ref ON conversations
		WHEN NEW.model_ref = 'fixture/C' BEGIN SELECT RAISE(ABORT, 'fixture save rejected'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, store.SetModel(ctx, scope, new("fixture/C"), "default"), "fixture save rejected")
	require.NoError(t, store.SetModel(ctx, scope, nil, "default"))
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var rows []map[string]any
	for _, path := range paths {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] == "topic model selection" {
				assert.Equal(t, float64(scope.ID()), row["conversation_id"])
				rows = append(rows, row)
			}
		}
	}
	require.Len(t, rows, 4)
	assert.Equal(t, "committed", rows[0]["outcome"])
	assert.Empty(t, rows[0]["previous_model_ref"])
	assert.Equal(t, "follow_default", rows[0]["previous_selection_mode"])
	assert.Equal(t, "fixture/default", rows[0]["previous_effective_model_ref"])
	assert.Equal(t, "fixed", rows[0]["selection_mode"])
	assert.Equal(t, "fixture/A", rows[0]["effective_model_ref"])
	rows = rows[1:]
	assert.Equal(t, "committed", rows[0]["outcome"])
	assert.Equal(t, "fixture/A", rows[0]["previous_model_ref"])
	assert.Equal(t, "fixed", rows[0]["previous_selection_mode"])
	assert.Equal(t, "fixture/A", rows[0]["previous_effective_model_ref"])
	assert.Equal(t, "fixed", rows[0]["selection_mode"])
	assert.Equal(t, "fixture/B", rows[0]["saved_model_ref"])
	assert.Equal(t, "fixture/B", rows[0]["effective_model_ref"])
	assert.Equal(t, "failed", rows[1]["outcome"])
	assert.Equal(t, "write_selection", rows[1]["stage"])
	assert.Equal(t, "fixture/C", rows[1]["requested_model_ref"])
	assert.NotContains(t, rows[1], "saved_model_ref")
	assert.NotContains(t, rows[1], "effective_model_ref")
	assert.Equal(t, "committed", rows[2]["outcome"])
	assert.Equal(t, "fixture/B", rows[2]["previous_model_ref"])
	assert.Equal(t, "follow_default", rows[2]["selection_mode"])
	assert.Equal(t, "", rows[2]["saved_model_ref"])
	assert.Equal(t, "fixture/default", rows[2]["effective_model_ref"])
}
