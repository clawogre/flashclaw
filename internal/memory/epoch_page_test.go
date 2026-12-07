package memory

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestEpochPageFailureDiagnostic(t *testing.T) {
	const epochID, base, lastTurn, target = int64(9), int64(10), int64(17), int64(21)
	const privateDetail = "synthetic storage detail with private conversation"
	for _, tc := range []struct {
		name, reason string
		cause        error
		after        int64
	}{
		{"first page empty", "unexpected_empty_page", nil, base},
		{"later page empty", "unexpected_empty_page", nil, lastTurn},
		{"storage error", "query_failed", errors.New(privateDetail), lastTurn},
		{"deadline", "query_timeout", fmt.Errorf("%s: %w", privateDetail, context.DeadlineExceeded), base},
		{"canceled", "query_canceled", fmt.Errorf("%s: %w", privateDetail, context.Canceled), base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.ErrorLevel)
			err := newEpochPageError(tc.cause, tc.after, target)
			require.NotContains(t, err.Error(), privateDetail)
			zap.New(core).Error("Workspace memory extraction failed", memoryFailureFields(err, zap.Int64("epoch_id", epochID))...)
			checkSummaryFailureLog(t, logs.All(), "Workspace memory extraction failed", map[string]any{
				"epoch_id": epochID, "stage": "read_epoch_turns", "reason": tc.reason,
				"after_turn_id": tc.after, "target_version": target,
			})
		})
	}
}
