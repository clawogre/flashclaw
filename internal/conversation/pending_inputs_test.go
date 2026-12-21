package conversation

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPendingReceiptsOnlyCommitAtDialogueHandoff(t *testing.T) {
	var batches [][]int64
	ctx, receipts := WithPendingInputReceipts(t.Context(), func(_ context.Context, ids []int64) error { batches = append(batches, slices.Clone(ids)); return nil })
	receipts.Include(11)
	receipts.Include(12)
	dispatch := func(ctx context.Context) {
		_, finish, err := DispatchModelRequest(ctx)
		require.NoError(t, err)
		finish()
	}
	dispatch(ctx)
	assert.Empty(t, batches, "a nested summary has not dispatched the user's messages")
	canceled, cancel := context.WithCancel(InputTransport(ctx))
	cancel()
	_, _, err := DispatchModelRequest(canceled)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, batches)
	dispatch(InputTransport(ctx))
	dispatch(InputTransport(ctx))
	receipts.Include(13)
	dispatch(InputTransport(ctx))
	assert.Equal(t, [][]int64{{11, 12}, {13}}, batches)
	failed := errors.New("reset removed receipt")
	ctx, receipts = WithPendingInputReceipts(t.Context(), func(context.Context, []int64) error { return failed })
	receipts.Include(14)
	work, release, err := DispatchModelRequest(InputTransport(ctx))
	require.ErrorIs(t, err, failed)
	assert.Nil(t, work)
	assert.Nil(t, release)
}
