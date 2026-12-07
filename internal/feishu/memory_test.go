package feishu

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
)

// The workspace loader remains independent of automatic extraction.
func TestHistoryOnlyLoadsExistingWorkspaceMemory(t *testing.T) {
	b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: zap.NewNop(),
		loadMemory: func(context.Context) string { return "shared notes fixture" },
		model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			require.Contains(t, messages[0].Content, "shared notes fixture")
			return "fixture reply", nil
		}),
		reply: func(context.Context, incoming, string) error { return nil },
	}
	b.turn(t.Context(), incoming{chat: "oc_private", id: "om_fixture", text: "history only", privateAuthorized: true})
}

// The shared memory scan must leave in-flight work intact and make durable
// inputs available for extraction after reopening the workspace.
func TestMappedMemoryRecoveryPauseAndRestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	store, channels, closeStore := openTestStore(t, dir)
	b := bot{cfg: fixtureConfig}
	channels.SetWorkspaceMemory(1)
	channels.RegisterConnection("feishu", scope.AppID, scope.UserOpenID, b.authorizeIdentity)
	session := bindFeishuFixture(t, channels, scope)
	native := resolveFixtureScope(t, store, scope)
	id, err := session.History.BeginTurn(ctx, session.Key, "live input")
	require.NoError(t, err)
	scopes, _, err := channels.WorkspaceScopes(ctx, 0, 8)
	require.NoError(t, err)
	require.Len(t, scopes, 1)
	pending, err := store.PendingEpochs(ctx, native, 0, 8)
	require.NoError(t, err)
	require.Empty(t, pending)
	require.NoError(t, session.History.AddUserInputs(ctx, session.Key, id, []conversation.UserInput{{Text: "saved before interruption"}}))
	closeStore()

	store, channels, closeStore = openTestStore(t, dir)
	defer closeStore()
	channels.SetWorkspaceMemory(1)
	channels.RegisterConnection("feishu", scope.AppID, scope.UserOpenID, b.authorizeIdentity)
	scopes, _, err = channels.WorkspaceScopes(ctx, 0, 8)
	require.NoError(t, err)
	require.Len(t, scopes, 1)
	native = scopes[0].Scope
	pending, err = store.PendingEpochs(ctx, native, 0, 8)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, id, pending[0].StableThrough)
	rows, err := store.History(ctx, native, 0, id, 8)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "unfinished", rows[0].State)
	require.Len(t, rows[0].Steps, 2)
	require.Equal(t, "saved before interruption", rows[0].Steps[1].Body)
}

func TestMappedMemoryDiscoveryRotatesAndChecksAuthorization(t *testing.T) {
	ctx := t.Context()
	store, channels := storetest.Open(t, t.TempDir())
	b := bot{cfg: fixtureConfig}
	channels.SetWorkspaceMemory(1)
	channels.RegisterConnection("feishu", b.cfg.AppID, b.cfg.UserOpenID, b.authorizeIdentity)
	group := scopeFor(b.cfg, incoming{chat: "oc_group", group: true})
	private := scopeFor(b.cfg, incoming{chat: "oc_private"})
	otherApp, otherAccount, unlisted, mismatched := group, group, group, group
	otherApp.AppID, otherAccount.UserOpenID = "cli_other", "ou_other"
	unlisted.ChatID, mismatched.ChatKind = "oc_unlisted", "p2p"
	for _, owner := range []feishuScope{otherApp, group, unlisted, mismatched, private, otherAccount} {
		session := bindFeishuFixture(t, channels, owner)
		id, err := session.History.BeginTurn(ctx, session.Key, "fixture")
		require.NoError(t, err)
		require.NoError(t, session.History.FinishTurn(ctx, session.Key, id, "reply"))
	}

	var admitted []feishuScope
	var epochs []int64
	var cursor int64
	for range 6 {
		page, next, err := channels.WorkspaceScopes(ctx, cursor, 1)
		require.NoError(t, err)
		if next == cursor {
			cursor = 0
			continue
		}
		cursor = next
		for _, source := range page {
			admitted = append(admitted, scopeFromIdentity(source.Identity))
			pending, err := store.PendingEpochs(ctx, source.Scope, 0, 1)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			epochs = append(epochs, pending[0].ID)
		}
	}
	require.Equal(t, []feishuScope{group, private, group}, admitted)
	require.NotEqual(t, epochs[0], epochs[1])
	require.Equal(t, epochs[0], epochs[2])
}
