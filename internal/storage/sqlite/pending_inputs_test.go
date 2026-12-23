package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPendingInboxSurvivesRestartWithoutReplayingDispatchedInput(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	require.NoError(t, CreateFresh(ctx, path))
	store, err := OpenExisting(ctx, path)
	require.NoError(t, err)
	one := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", ChatKind: "group", Chat: "-3", Thread: "topic:4"}
	other := one
	other.Thread = "topic:5"
	allow := func(_ context.Context, k Identity) error {
		if k != one && k != other {
			return ErrNotFound
		}
		return nil
	}
	c := NewChannels(store, MediaRoots{})
	p := c.PendingInbox(one, allow)
	sibling := c.PendingInbox(other, allow)
	save := func(p PendingInbox, key, body string) int64 {
		id, err := p.Save(ctx, key, []byte(body))
		require.NoError(t, err)
		return id
	}
	sent := save(p, "1", "dispatched")
	first := save(p, "2", "first unsent")
	second := save(p, "3", "second unsent")
	foreign := save(sibling, "2", "different topic")
	assert.Zero(t, save(p, "2", "edited copy"))
	require.NoError(t, p.Acknowledge(ctx, []int64{sent}))
	require.NoError(t, store.Close())
	store, err = OpenExisting(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	c = NewChannels(store, MediaRoots{})
	p = c.PendingInbox(one, allow)
	assert.Zero(t, save(p, "1", "redelivered after restart"))
	sibling = c.PendingInbox(other, allow)
	scoped := func(_ context.Context, k Identity) error {
		if k == one {
			return nil
		}
		return ErrNotFound
	}
	ids, err := c.PendingInputScopes(ctx, one, scoped)
	require.NoError(t, err)
	assert.Equal(t, []Identity{one}, ids)
	require.ErrorIs(t, p.Acknowledge(ctx, []int64{first, foreign}), ErrConflict)
	escaped, err := c.PendingInbox(other, scoped).Load(ctx)
	require.ErrorIs(t, err, ErrNotFound)
	assert.Empty(t, escaped)
	rows, err := p.Load(ctx)
	require.NoError(t, err)
	assert.Equal(t, []PendingInput{{ID: first, NativeKey: "2", Payload: []byte("first unsent")}, {ID: second, NativeKey: "3", Payload: []byte("second unsent")}}, rows)
	later := save(p, "4", "after dequeue")
	require.NoError(t, p.Acknowledge(ctx, []int64{first, second}))
	rows, err = p.Load(ctx)
	require.NoError(t, err)
	assert.Equal(t, []PendingInput{{ID: later, NativeKey: "4", Payload: []byte("after dequeue")}}, rows)
	require.NoError(t, p.Clear(ctx))
	require.ErrorIs(t, p.Acknowledge(ctx, []int64{later}), ErrConflict)
	assert.Zero(t, save(p, "4", "discarded input redelivered after reset"))
	assert.Zero(t, save(p, "1", "dispatched input redelivered after reset"))
	fresh := save(p, "5", "new generation")
	rows, err = p.Load(ctx)
	require.NoError(t, err)
	assert.Equal(t, []PendingInput{{ID: fresh, NativeKey: "5", Payload: []byte("new generation")}}, rows)
	rows, err = sibling.Load(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, foreign, rows[0].ID)
}
