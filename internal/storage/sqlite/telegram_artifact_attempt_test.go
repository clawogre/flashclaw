package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestTelegramArtifactAttemptBatchIsAtomicAndSurvivesReset(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	store, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	key := conversation.Key{ChatID: -3, ThreadID: 4}
	identity := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", ChatKind: "group", Chat: "-3", Thread: "topic:4"}
	history, err := store.BindTextHistory(ctx, identity, nil, key, allowFixture, false)
	require.NoError(t, err)
	scope := conversation.ShellJobScope{Key: key}
	require.NoError(t, history.ClaimTelegramArtifactAttempt(ctx, scope, []int64{20, 20}))
	require.ErrorIs(t, history.ClaimTelegramArtifactAttempt(ctx, scope, []int64{10, 20}), ErrTelegramArtifactAttemptExists)
	require.NoError(t, history.ClaimTelegramArtifactAttempt(ctx, scope, []int64{10}), "overlapping batch must roll back in full")
	require.NoError(t, history.ResetContext(ctx, key))
	require.ErrorIs(t, history.ClaimTelegramArtifactAttempt(ctx, scope, []int64{30}), ErrTelegramArtifactAttemptExists)
	scope.Generation, err = history.ShellGeneration(ctx, key)
	require.NoError(t, err)
	require.ErrorIs(t, history.ClaimTelegramArtifactAttempt(ctx, scope, []int64{20}), ErrTelegramArtifactAttemptExists)
	require.NoError(t, history.ClaimTelegramArtifactAttempt(ctx, scope, []int64{30}))
	key.ThreadID++
	identity.Thread = "topic:5"
	other, err := store.BindTextHistory(ctx, identity, nil, key, allowFixture, false)
	require.NoError(t, err)
	require.NoError(t, other.ClaimTelegramArtifactAttempt(ctx, conversation.ShellJobScope{Key: key}, []int64{20}))
}
