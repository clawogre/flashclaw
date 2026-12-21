package servicelog

import (
	"context"

	"go.uber.org/zap"

	"flashclaw/internal/generatedid"
)

// PublicSummary is metadata only. It can follow an accepted segment into a
// channel queue without retaining its text or its model context.
type PublicSummary struct{ log *zap.Logger }

func NewPublicSummary(ctx context.Context) PublicSummary {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	turn, _ := ctx.Value(turnLogKey{}).(string)
	if logger == nil || !logger.Core().Enabled(zap.DebugLevel) {
		return PublicSummary{}
	}
	return PublicSummary{logger.With(zap.String("turn_id", turn), zap.String("summary_id", generatedid.New(generatedid.Summary)))}
}

func (a *InferenceAttempt) PublicSummary(index int) PublicSummary {
	if !a.DebugEnabled() {
		return PublicSummary{}
	}
	return PublicSummary{a.log.With(zap.String("summary_id", generatedid.New(generatedid.Summary)), zap.Int("summary_index", index))}
}

func (s PublicSummary) Enabled() bool { return s.log != nil }

func (s PublicSummary) Log(stage, outcome string, fields ...zap.Field) {
	if s.log != nil {
		s.log.Debug("public summary", append([]zap.Field{zap.String("stage", stage), zap.String("outcome", outcome)}, fields...)...)
	}
}
