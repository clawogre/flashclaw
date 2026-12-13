package tools

import (
	"context"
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

func TestBoundToolFileLogSkipsCanceledHandler(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	binding, cancel := context.WithCancel(ctx)
	defer cancel()
	calls := 0
	binding = withTurnTool(binding, turnTool{def: Definition{Name: "fixture"}, execute: func(context.Context, string) TurnResult {
		calls++
		return TurnResult{}
	}})
	bound := ForTurn(binding, nil)
	require.NotNil(t, bound)
	cancel()
	result := bound.ExecuteLogged(ctx, conversation.ToolCall{ID: "canceled-bound", Name: "fixture", Arguments: "{}"}, 0)
	assert.Contains(t, result.Output, "tool call canceled")
	assert.Zero(t, calls)
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var log strings.Builder
	for _, path := range paths {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		log.Write(body)
	}
	assert.Contains(t, log.String(), `"tool_call_id":"canceled-bound"`)
	assert.Contains(t, log.String(), `"stage":"execution","outcome":"skipped","reason":"context_ended"`)
	assert.NotContains(t, log.String(), `"outcome":"started"`)
	assert.NotContains(t, log.String(), `"outcome":"returned"`)
}
