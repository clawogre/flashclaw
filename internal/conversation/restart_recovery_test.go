package conversation

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
)

func TestRecoveryHandoff(t *testing.T) {
	for _, tc := range []struct {
		name                                                        string
		stopDuringNotice, noticeFails, revokeAfterClaim, claimFails bool
		want                                                        []string
	}{
		{name: "claimed then dispatched", want: []string{"claim", "notice", "turn"}},
		{name: "notice failure still dispatches", noticeFails: true, want: []string{"claim", "notice", "turn"}},
		{name: "stop requeues before dispatch", stopDuringNotice: true, want: []string{"claim", "notice", "save"}},
		{name: "revocation after claim", revokeAfterClaim: true, want: []string{"claim"}},
		{name: "claim failure", claimFails: true, want: []string{"claim"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			work = WithShutdownGrace(work, t.Context())
			previous := RecoveryProgress{MessageID: "ok", Text: "previous", InterruptedTurnRowID: 71}
			var calls []string
			allowed := true
			recovery := &Recovery{
				Claim: func(context.Context) (RecoveryProgress, bool, error) {
					calls = append(calls, "claim")
					allowed = !tc.revokeAfterClaim
					if tc.claimFails {
						return RecoveryProgress{}, false, errors.New("synthetic storage failure")
					}
					return previous, true, nil
				},
				Save: func(ctx context.Context, receipt RecoveryProgress) error {
					assert.NoError(t, ctx.Err())
					assert.Equal(t, previous, receipt)
					calls = append(calls, "save")
					return nil
				},
			}
			recovery.Resume(work, zap.NewNop(), func(context.Context) bool { return allowed }, func(_ context.Context, receipt RecoveryProgress) (RecoveryProgress, error) {
				assert.Equal(t, previous, receipt)
				calls = append(calls, "notice")
				if tc.stopDuringNotice {
					stop(ErrShutdown)
					return RecoveryProgress{}, context.Canceled
				}
				if tc.noticeFails {
					return RecoveryProgress{}, errors.New("synthetic delivery failure")
				}
				return RecoveryProgress{MessageID: previous.MessageID, Text: previous.Text}, nil
			}, func(context.Context) {
				assert.EqualValues(t, 71, recovery.ClaimedTurnRowID())
				calls = append(calls, "turn")
			})
			stop(ErrShutdown)
			recovery.Stop(work, nil, "", zap.NewNop(), func(context.Context, []string) ShutdownNoticeResult {
				t.Error("no new shutdown progress expected")
				return ShutdownNoticeResult{}
			})
			assert.Equal(t, tc.want, calls)
		})
	}
}

func TestSharedServiceShutdownBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, stop := context.WithCancel(t.Context())
		defer stop()
		shared, closeShared := ShareServiceShutdown(parent)
		defer closeShared()
		first, firstOutput, firstObserve, closeFirst := ServiceShutdown(shared)
		defer closeFirst()
		second, secondOutput, secondObserve, closeSecond := ServiceShutdown(shared)
		defer closeSecond()
		assert.Equal(t, firstOutput, secondOutput)
		stop()
		firstObserve()
		secondObserve()
		assert.True(t, IsShutdown(first))
		assert.True(t, IsShutdown(second))
		assert.NoError(t, firstOutput.Err())
		<-firstOutput.Done()
		assert.ErrorIs(t, context.Cause(secondOutput), context.DeadlineExceeded)
	})
}
