package storetest

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestWorkspaceCopiesAreIsolatedAndReopenKeepsHistory(t *testing.T) {
	dir := t.TempDir()
	key := conversation.Key{ChatID: 42}
	identity := TelegramIdentity(key)
	ctx := t.Context()
	first, channels := Open(t, dir)
	history := Bind(t, channels, identity, key).History
	id, err := history.BeginTurn(ctx, key, "original fixture input")
	require.NoError(t, err)
	require.NoError(t, history.FinishTurn(ctx, key, id, "fixture reply"))

	_, independent := Open(t, t.TempDir())
	empty, err := Bind(t, independent, identity, key).History.OldestTurns(ctx, key, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Empty(t, empty)

	require.NoError(t, first.Close())
	_, reopened := Open(t, dir)
	rows, err := Bind(t, reopened, identity, key).History.OldestTurns(ctx, key, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "original fixture input", rows[0].User)
	require.Equal(t, "fixture reply", rows[0].Assistant)
}
