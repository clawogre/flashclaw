package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/viking/vikingtest"
)

type incognitoFixtureModel func(context.Context, []conversation.Message) (string, error)

func (m incognitoFixtureModel) Complete(ctx context.Context, msg []conversation.Message) (string, error) {
	return m(ctx, msg)
}

func TestIncognitoPersistsHistoryAndNeverExtractsIt(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "prompts"), 0700))
	for name, body := range map[string]string{"DEFAULT.md": "unselected default prompt", "SELECTED.md": "selected prompt snapshot"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "prompts", name), []byte(body), 0600))
	}
	media, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer media.Close()
	dbPath := filepath.Join(dir, sqlite.Filename)
	store, err := sqlite.Open(ctx, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	identity := sqlite.Identity{Channel: "telegram", Connector: "fixture", Principal: "owner", ChatKind: "group", Chat: "fixture", Thread: "topic:1"}
	var req []conversation.Message
	var prompt string
	var requests int
	model := incognitoFixtureModel(func(ctx context.Context, msg []conversation.Message) (string, error) {
		_, release, err := conversation.DispatchModelRequest(conversation.InputTransport(ctx))
		if err != nil {
			return "", err
		}
		defer release()
		requests++
		req = append([]conversation.Message(nil), msg...)
		prompt = conversation.SystemPrompt(ctx, "normal provider prompt")
		return "answer fixture", nil
	})
	open := func() (*sqlite.Channels, *sqlite.ChannelSession, sqlite.Scope) {
		channels := sqlite.NewChannels(store, sqlite.MediaRoots{Images: media}, sqlite.WithIncognitoPrompts(dir, func(channel string) string { return "built-in " + channel }))
		bound, err := channels.Bind(ctx, identity, nil, conversation.Key{ChatID: -1, ThreadID: 1}, model, allowTestScope, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, bound.Close()) })
		scope, err := store.Lookup(ctx, identity, allowTestScope)
		require.NoError(t, err)
		return channels, bound, scope
	}
	channels, bound, scope := open()
	withMemory := conversation.WithWorkspaceMemory(ctx, func(context.Context) string { return "workspace memory fixture" })
	_, err = bound.Session.Reply(withMemory, "normal before")
	require.NoError(t, err)
	normalBefore, err := store.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	j := channels.PendingInbox(identity, allowTestScope)
	_, err = j.Save(ctx, "old", []byte("previously queued text"))
	require.NoError(t, err)
	reset, err := j.SaveIncognitoReset(ctx, "reset", []byte("/new 无痕"))
	require.NoError(t, err)
	input, err := j.Save(ctx, "A", []byte("incognito raw input"))
	require.NoError(t, err)
	dup, err := j.SaveIncognitoReset(ctx, "reset", []byte("/new 无痕"))
	require.NoError(t, err)
	require.Zero(t, dup, "redelivery must not clear A")
	// The old worker has not executed the reset. Reopen before any command runs.
	require.NoError(t, store.Close())
	store, err = sqlite.Open(ctx, dbPath)
	require.NoError(t, err)
	channels, bound, scope = open()
	j = channels.PendingInbox(identity, allowTestScope)
	rows, err := j.Load(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.True(t, rows[0].IncognitoReset)
	require.Equal(t, reset, rows[0].ID)
	require.Equal(t, input, rows[1].ID)
	_, err = bound.Session.Reply(withMemory, string(rows[1].Payload))
	require.ErrorIs(t, err, conversation.ErrPromptSelectionPending)
	require.Equal(t, 1, requests, "no request for A before reset or confirmation")
	require.NoError(t, bound.History.ResetIncognito(ctx, bound.Key, reset))
	menu, err := bound.History.IncognitoMenu(ctx, bound.Key)
	require.NoError(t, err)
	require.Equal(t, []sqlite.PromptChoice{{Name: "DEFAULT.md"}, {Name: "SELECTED.md"}}, menu.Choices)
	_, err = bound.Session.Reply(withMemory, "must not dispatch before selection")
	require.ErrorIs(t, err, conversation.ErrPromptSelectionPending)
	waiter := make(chan error, 1)
	go func() { waiter <- bound.History.AwaitPromptSelection(ctx, bound.Key) }()
	toggle, err := channels.ChangeIncognito(ctx, identity, allowTestScope, menu.Token, menu.Revision, 1)
	require.NoError(t, err)
	select {
	case err := <-waiter:
		t.Fatalf("toggle released the wait: %v", err)
	default:
	}
	require.NoError(t, bound.History.ResetIncognito(ctx, bound.Key, reset))
	replayed, err := bound.History.IncognitoMenu(ctx, bound.Key)
	require.NoError(t, err)
	require.Equal(t, toggle, replayed, "replaying the reset must retain the live menu and choices")
	_, err = channels.ChangeIncognito(ctx, identity, allowTestScope, menu.Token, menu.Revision, -1)
	require.ErrorIs(t, err, sqlite.ErrStalePromptSelection)
	confirmed, err := channels.ChangeIncognito(ctx, identity, allowTestScope, toggle.Token, toggle.Revision, -1)
	require.NoError(t, err)
	require.True(t, confirmed.Confirmed)
	select {
	case err := <-waiter:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("confirmed selection did not release the worker")
	}
	rows, err = j.Load(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1, "confirmation retires only the reset command")
	inputCtx, receipts := conversation.WithPendingInputReceipts(withMemory, j.Acknowledge)
	receipts.Include(rows[0].ID)
	_, err = bound.Session.Reply(inputCtx, string(rows[0].Payload))
	require.NoError(t, err)
	require.Equal(t, 2, requests)
	rows, err = j.Load(ctx)
	require.NoError(t, err)
	require.Empty(t, rows, "A must not be replayed after transport receipt")
	assert.Equal(t, "selected prompt snapshot\n\nbuilt-in telegram", prompt)
	assert.NotContains(t, req[0].Content, "workspace memory fixture")
	assert.NotContains(t, req[0].Content, "normal before")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "prompts", "SELECTED.md"), []byte("changed after confirmation"), 0600))
	require.NoError(t, store.Close())
	store, err = sqlite.Open(ctx, dbPath)
	require.NoError(t, err)
	_, bound, scope = open()
	_, err = bound.Session.Reply(withMemory, "incognito after restart")
	require.NoError(t, err)
	assert.Contains(t, req[0].Content, "incognito raw input")
	assert.Equal(t, "selected prompt snapshot\n\nbuilt-in telegram", prompt)
	active, err := store.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	require.NoError(t, store.Compact(ctx, scope, active.ID, active.StableThrough, active.StableThrough, "incognito summary fixture", true, time.Now()))
	active, err = store.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	assert.False(t, active.MemorySafe)
	_, err = bound.Session.Reply(withMemory, "incognito after compression")
	require.NoError(t, err)
	require.NoError(t, bound.Session.Reset(ctx))
	_, err = bound.Session.Reply(withMemory, "normal after")
	require.NoError(t, err)
	assert.Equal(t, "normal provider prompt", prompt)
	assert.Contains(t, req[0].Content, "workspace memory fixture")
	assert.NotContains(t, req[0].Content, "incognito summary fixture")
	normalAfter, err := store.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	var extracted []string
	worker, err := Open(dir, new(vikingtest.Entries), nil, func(_ context.Context, _ string, payload string) (string, error) {
		assert.NotContains(t, payload, "incognito")
		var material dailyInput
		require.NoError(t, json.Unmarshal([]byte(payload), &material))
		for _, turn := range material.Turns {
			extracted = append(extracted, turn.User)
		}
		return `[]`, nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer worker.Close()
	epochs, err := store.PendingEpochs(ctx, scope, 0, 100)
	require.NoError(t, err)
	ids := make([]int64, 0, len(epochs))
	for _, epoch := range epochs {
		ids = append(ids, epoch.ID)
		require.NoError(t, worker.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, time.Now(), nil))
	}
	assert.Contains(t, ids, normalBefore.ID)
	assert.Contains(t, ids, normalAfter.ID)
	assert.Equal(t, []string{"normal before", "normal after"}, extracted)
}
