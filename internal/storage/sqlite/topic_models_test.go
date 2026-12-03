package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestTopicModelSurvivesResetAndReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "db", "history.sqlite3")
	store, err := Open(ctx, path)
	require.NoError(t, err)
	key := conversation.Key{ChatID: -10042, ThreadID: 2}
	other := conversation.Key{ChatID: key.ChatID, ThreadID: 3}
	require.NoError(t, store.SetTopicModel(ctx, key, "provider/model"))
	require.NoError(t, store.ResetContext(ctx, key))
	require.NoError(t, store.Close())
	store, err = Open(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	ref, err := store.TopicModel(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "provider/model", ref)
	ref, err = store.TopicModel(ctx, other)
	require.NoError(t, err)
	assert.Empty(t, ref)
	require.NoError(t, store.SetTopicModel(ctx, key, ""))
	ref, err = store.TopicModel(ctx, key)
	require.NoError(t, err)
	assert.Empty(t, ref)
}
