package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite/single"
)

func TestWorkspaceExtractionContinuesAfterAnotherScopeFails(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := single.Open(ctx, filepath.Join(root, single.Filename))
	require.NoError(t, err)
	defer store.Close()
	identity := single.Identity{Channel: "telegram", Connector: "bot", Principal: "owner",
		ChatKind: "group", Chat: "group", Thread: "root"}
	authorize := func(context.Context, single.Identity) error { return nil }
	start := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	writeTurn := func(scope single.Scope, body string, excluded bool) int64 {
		t.Helper()
		id, err := store.StartTurn(ctx, scope, single.Input{Body: body}, excluded, start)
		require.NoError(t, err)
		require.NoError(t, store.FinishTurn(ctx, scope, id, "silent", nil, start))
		return id
	}
	a, err := store.Resolve(ctx, identity, nil, authorize)
	require.NoError(t, err)
	writeTurn(a, "failure", false)
	identity.Thread = "topic:42"
	b, err := store.Resolve(ctx, identity, nil, authorize)
	require.NoError(t, err)
	writeTurn(b, "excluded", true)
	last := writeTurn(b, "eligible", false)
	var seen []string
	worker, err := Open(root, "", nil, nil, func(_ context.Context, kind string, payload string) (string, error) {
		require.Equal(t, "day", kind)
		var input dailyInput
		require.NoError(t, json.Unmarshal([]byte(payload), &input))
		require.Len(t, input.Turns, 1)
		seen = append(seen, input.Turns[0].User)
		if input.Turns[0].User == "failure" {
			return "", context.DeadlineExceeded
		}
		return noChange, nil
	}, zap.NewNop(), WithoutTelegramQueue())
	require.NoError(t, err)
	defer worker.Close()
	require.NoError(t, worker.ActivateWorkspaceMemory(ctx, store, "UTC", start,
		func(ctx context.Context, after int64, limit int) ([]single.ScopedIdentity, int64, error) {
			return store.AuthorizedPage(ctx, identity.Channel, identity.Connector, identity.Principal, after, limit, authorize)
		}, nil))
	worker.drainWorkspace(ctx)
	assert.Equal(t, []string{"failure", "eligible"}, seen)
	aEpoch, err := store.ActiveEpoch(ctx, a)
	require.NoError(t, err)
	assert.Zero(t, aEpoch.MemorizedThrough)
	bEpoch, err := store.ActiveEpoch(ctx, b)
	require.NoError(t, err)
	assert.Equal(t, last, bEpoch.MemorizedThrough)
}
