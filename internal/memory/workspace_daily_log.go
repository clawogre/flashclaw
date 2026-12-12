package memory

import (
	"context"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
)

func workspaceDailyLog(ctx context.Context, scope sqlite.Scope, epochID int64, operation, stage, outcome string, details ...zap.Field) {
	fields := []zap.Field{zap.Int64("conversation_id", scope.ID()), zap.Int64("epoch_id", epochID),
		zap.String("operation", operation), zap.String("stage", stage), zap.String("outcome", outcome)}
	servicelog.Debug(ctx, "workspace daily memory", append(fields, details...)...)
}

func workspaceDailyFields(day string, epoch sqlite.Epoch, through int64) []zap.Field {
	return []zap.Field{zap.String("day", day), zap.Int64("memorized_before", epoch.MemorizedThrough), zap.Int64("target_through", through)}
}

func workspaceDailyCheckpoint(ctx context.Context, scope sqlite.Scope, epoch sqlite.Epoch, day string, through int64, operation, decision string, advances bool, err error) error {
	fields := append(workspaceDailyFields(day, epoch, through), zap.String("decision", decision), zap.Error(err))
	outcome := "failed"
	if err == nil {
		outcome = "saved"
		after := epoch.MemorizedThrough
		if advances {
			after = through
		}
		fields = append(fields, zap.Int64("memorized_after", after))
	}
	workspaceDailyLog(ctx, scope, epoch.ID, operation, "checkpoint", outcome, fields...)
	return err
}

func memorizeWorkspaceNoChange(ctx context.Context, store *sqlite.Store, scope sqlite.Scope, epoch sqlite.Epoch, day, reason string) error {
	err := store.MemorizeNoChange(ctx, scope, epoch.ID, epoch.MemorizedThrough, epoch.StableThrough)
	return workspaceDailyCheckpoint(ctx, scope, epoch, day, epoch.StableThrough, "extract", reason, true, err)
}
