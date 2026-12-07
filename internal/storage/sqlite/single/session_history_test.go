package single

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

type sessionHistoryModel struct {
	complete func(context.Context, []conversation.Message) (string, error)
}

func (m sessionHistoryModel) Complete(ctx context.Context, messages []conversation.Message) (string, error) {
	return m.complete(ctx, messages)
}

func (m sessionHistoryModel) Summarize(context.Context, string) (string, error) {
	return "Short summary.", nil
}

type selectingHistoryModel struct {
	sessionHistoryModel
	resolve func(string) (conversation.Model, error)
}

func (m selectingHistoryModel) ResolveTopicModel(ref string) (conversation.Model, error) {
	return m.resolve(ref)
}

func TestTextSessionHistoryAcrossChannels(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	store, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() {
		if store != nil {
			assert.NoError(t, store.Close())
		}
	})

	key := conversation.Key{ChatID: 23, ThreadID: 4}
	telegram := Identity{Channel: "telegram", Connector: "bot", Principal: "owner",
		ChatKind: "group", Chat: "-23", Thread: "topic:4"}
	feishu := Identity{Channel: "feishu", Connector: "app", Principal: "owner",
		ChatKind: "private", Chat: "chat", Thread: "root"}
	allowed := true
	authorize := func(_ context.Context, identity Identity) error {
		if allowed && (identity == telegram || identity == feishu) {
			return nil
		}
		return ErrNotFound
	}

	tg, err := store.BindTextHistory(ctx, telegram, nil, key, authorize, false)
	require.NoError(t, err)
	fs, err := store.BindTextHistory(ctx, feishu, nil, key, authorize, true)
	require.NoError(t, err)
	require.NotEqual(t, tg.scope.ID(), fs.scope.ID())

	var route string
	calls := []conversation.ToolCall{{ID: "same-id", Name: "read_file", Arguments: "{}"}}
	model := sessionHistoryModel{complete: func(ctx context.Context, _ []conversation.Message) (string, error) {
		route = conversation.RoutingSessionID(ctx)
		record, err := conversation.RecordToolRound(ctx, "first batch", calls)
		require.NoError(t, err)
		require.NoError(t, record(0, "saved output"))
		for _, want := range []string{"follow-up A", "follow-up B"} {
			batch, err := conversation.TakeFollowUps(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{want}, batch)
		}
		record, err = conversation.RecordToolRound(ctx, "second batch", calls)
		require.NoError(t, err)
		require.NoError(t, record(0, "second output"))
		return "saved answer", nil
	}}
	followups := []string{"follow-up A", "follow-up B"}
	turnCtx := conversation.WithFollowUpSource(ctx, func() ([]string, error) {
		batch := followups[:1]
		followups = followups[1:]
		return batch, nil
	})
	tgSession := conversation.New(model, tg, key)
	reply, err := tgSession.Reply(conversation.WithReplyTarget(turnCtx, "prior reference"), strings.Repeat("initial ", 50))
	require.NoError(t, err)
	assert.Equal(t, "saved answer", reply)
	require.NotEmpty(t, route)

	silent := conversation.New(sessionHistoryModel{complete: func(ctx context.Context, messages []conversation.Message) (string, error) {
		require.Len(t, messages, 1)
		assert.Equal(t, "Feishu input", messages[0].Content)
		return "", nil
	}}, fs, key)
	_, err = silent.Reply(conversation.WithSilentCompletion(ctx, func() bool { return true }), "Feishu input")
	require.NoError(t, err)
	fsState, err := fs.LoadContext(ctx, key)
	require.NoError(t, err)
	fsRows, err := store.History(ctx, fs.scope, 0, fsState.LastID, 1)
	require.NoError(t, err)
	require.Len(t, fsRows, 1)
	assert.Equal(t, "silent", fsRows[0].State)
	assert.True(t, fsRows[0].MemoryExcluded)

	state, err := tg.LoadContext(ctx, key)
	require.NoError(t, err)
	answered := state.LastID
	rows, err := tg.NewestTurns(ctx, key, 0, answered, 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "prior reference", rows[0].MemoryReplyTarget)
	assert.ErrorIs(t, fs.AddTurnInputs(ctx, key, answered, "wrong scope"), ErrNotFound)
	assert.ErrorIs(t, tg.AddTurnInputs(ctx, conversation.Key{ChatID: 24}, answered, "wrong key"), ErrNotFound)

	interrupted, err := tg.BeginTurn(ctx, key, "interrupted work")
	require.NoError(t, err)
	_, err = tg.SaveToolRound(ctx, key, interrupted, "unrecorded tool", calls)
	require.NoError(t, err)
	assert.ErrorIs(t, fs.AddTurnInputs(ctx, key, interrupted, "wrong scope"), ErrNotFound)
	require.NoError(t, tg.SetTopicModel(ctx, key, "provider/model"))

	require.NoError(t, store.Close())
	store = nil
	store, err = Open(ctx, path)
	require.NoError(t, err)
	tg, err = store.BindTextHistory(ctx, telegram, nil, key, authorize, false)
	require.NoError(t, err)
	require.NoError(t, tg.Recover(ctx, key))
	recovered, err := tg.LoadContext(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, interrupted, recovered.StableID)
	selectedModel := sessionHistoryModel{complete: func(ctx context.Context, messages []conversation.Message) (string, error) {
		assert.Equal(t, route, conversation.RoutingSessionID(ctx))
		require.Len(t, messages, 9)
		assert.Equal(t, "first batch", messages[1].Content)
		assert.Equal(t, "saved output", messages[1].ToolRound.Calls[0].HistoryResult())
		assert.Equal(t, "follow-up A", messages[2].Content)
		assert.Equal(t, "follow-up B", messages[3].Content)
		assert.Equal(t, "second batch", messages[4].Content)
		assert.Equal(t, "saved answer", messages[5].Content)
		assert.Contains(t, messages[6].Content, "Unfinished historical user input")
		assert.Contains(t, messages[7].ToolRound.Calls[0].HistoryResult(), "execution status unknown")
		return "after recovery", nil
	}}
	tgSession = conversation.New(selectingHistoryModel{
		resolve: func(ref string) (conversation.Model, error) {
			assert.Equal(t, "provider/model", ref)
			return selectedModel, nil
		},
	}, tg, key)
	_, err = tgSession.Reply(ctx, "next")
	require.NoError(t, err)

	applied, err := tg.SaveCompaction(ctx, key, recovered, answered, "stale summary")
	require.NoError(t, err)
	assert.False(t, applied)
	state, err = tg.LoadContext(ctx, key)
	require.NoError(t, err)
	applied, err = tg.SaveCompaction(ctx, key, state, answered, "prefix summary")
	require.NoError(t, err)
	require.True(t, applied)
	compacted, err := tg.LoadContext(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, answered, compacted.ThroughID)
	assert.Equal(t, state.LastID, compacted.LastID)
	result, err := tgSession.Compact(ctx)
	require.NoError(t, err)
	assert.Equal(t, conversation.CompactionApplied, result.Outcome)

	require.NoError(t, tgSession.Reset(ctx))
	reset, err := tg.LoadContext(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, state.LastID, reset.ThroughID)
	assert.Empty(t, reset.Summary)
	ref, err := tg.TopicModel(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "provider/model", ref)
	newRoute, err := tg.RoutingSessionID(ctx, key)
	require.NoError(t, err)
	assert.NotEqual(t, route, newRoute)
	archive, err := tg.NewestTurns(ctx, key, 0, reset.LastID, 3)
	require.NoError(t, err)
	require.Len(t, archive, 3)
	assert.Equal(t, answered, archive[2].ID)
	assert.Equal(t, "saved answer", archive[2].Assistant)

	allowed = false
	_, err = tg.LoadContext(ctx, key)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = tg.BeginTurn(ctx, key, "revoked")
	assert.ErrorIs(t, err, ErrNotFound)
}
