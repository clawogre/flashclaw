package viking

import (
	"context"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

const importEvent = "Viking memory import"

// Scoped to one submission. Do not emit a new event for identical polls, or
// log source text, returned fragments, credentials or whole response objects.
type importObservation struct {
	started                            time.Time
	polls                              int
	status, stage, readState, decision string
	fragments, bodyBytes               int
}

func (o *importObservation) task(ctx context.Context, status, stage string) {
	if o.polls > 1 && status == o.status && stage == o.stage {
		return
	}
	o.status, o.stage = status, stage
	servicelog.Debug(ctx, importEvent, zap.String("event", "task_state"), zap.String("task_status", status), zap.String("task_stage", stage), zap.Int("poll", o.polls))
}
func (o *importObservation) read(ctx context.Context, state string, parts []string) {
	size := 0
	for _, p := range parts {
		size += len(p)
	}
	if state == o.readState && len(parts) == o.fragments && size == o.bodyBytes {
		return
	}
	o.readState, o.fragments, o.bodyBytes = state, len(parts), size
	servicelog.Debug(ctx, importEvent, zap.String("event", "readback"), zap.String("read_state", state), zap.Int("fragments", o.fragments), zap.Int("read_bytes", size), zap.Int("poll", o.polls))
}
func (o *importObservation) finish(ctx context.Context, err error) {
	outcome := "success"
	if err != nil {
		outcome = "failed"
	}
	servicelog.Debug(ctx, importEvent, zap.String("event", "finish"), zap.String("outcome", outcome), zap.String("decision", o.decision), zap.String("task_status", o.status), zap.String("task_stage", o.stage), zap.String("last_read_state", o.readState), zap.Int("fragments", o.fragments), zap.Int("read_bytes", o.bodyBytes), zap.Int("polls", o.polls), zap.Int64("elapsed_ms", time.Since(o.started).Milliseconds()))
}
