package conversation

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

const RestartProgressLine = "🟢 服务已经重启"
const shutdownProgressPrefix = "🔴 服务正在退出"
const ShutdownProgressLine = shutdownProgressPrefix + "…"

func versionSuffix(version string) string {
	if version == "" {
		return ""
	}
	return "（" + version + "）"
}

func RestartProgressWithVersion(version string) string {
	return RestartProgressLine + versionSuffix(version)
}

func ShutdownProgressWithVersion(version string) string {
	return shutdownProgressPrefix + versionSuffix(version) + "…"
}

type RecoveryProgress struct {
	MessageID string
	Text      string
	// InterruptedTurnRowID identifies a persisted input turn, not an
	// authorization or evidence that a side effect succeeded.
	InterruptedTurnRowID  int64
	InterruptedGeneration int64
}

// ShutdownNoticeResult counts only new lines that received a valid platform
// acknowledgement. Receipt is the last confirmed page and can be reused even
// when a later page was not confirmed.
type ShutdownNoticeResult struct {
	Receipt        RecoveryProgress
	ConfirmedLines int
}

// Recovery owns the restart handoff for one serial conversation worker.
type Recovery struct {
	Save           func(context.Context, RecoveryProgress) error
	RecordProgress func(context.Context, RecoveryProgress) error
	Claim          func(context.Context) (RecoveryProgress, bool, error)

	// LogScope identifies the storage slot (one marker per conversation).
	LogScope             []zap.Field
	InterruptedTurnID    string
	InterruptedTurnRowID int64
	Interrupted          bool
	pendingDispatch      bool
	claimedTurnRowID     int64
	claimedGeneration    int64
	progress             RecoveryProgress
}

func (r *Recovery) log(ctx context.Context, stage, outcome string, fields ...zap.Field) {
	// Keep reusable scope fields immutable across events.
	entry := []zap.Field{zap.String("stage", stage), zap.String("outcome", outcome)}
	servicelog.Debug(ctx, "restart recovery", append(append(entry, r.LogScope...), fields...)...)
}

// LogResumeTurn records entry into the restart turn after the channel's final
// ownership checks. Dispatching the worker alone does not reach this boundary.
func (r *Recovery) LogResumeTurn(ctx context.Context, turnID string) {
	r.log(ctx, "resume_turn", "started", zap.String("resume_turn_id", turnID))
}

// LogResumeTurnSkipped records a channel decision after the shared handoff
// has dispatched work but before the channel enters ReplyAfterRestart.
func (r *Recovery) LogResumeTurnSkipped(ctx context.Context, turnID, checkpoint, reason string) {
	if ctx.Err() != nil {
		reason = "context_canceled"
	}
	fields := []zap.Field{zap.String("checkpoint", checkpoint), zap.String("reason", reason)}
	if turnID != "" {
		fields = append(fields, zap.String("resume_turn_id", turnID))
	}
	r.log(ctx, "resume_turn", "skipped", fields...)
}

// ClaimedTurnRowID reports the original turn from the current restart marker.
// Old and notice-only markers have no original row.
func (r *Recovery) ClaimedTurnRowID() int64 {
	return r.claimedTurnRowID
}

// ClaimedOrigin returns the persisted origin and the generation verified by
// storage at marker claim time. Callers must still verify current ownership.
func (r *Recovery) ClaimedOrigin() (rowID, generation int64) {
	if r == nil {
		return 0, 0
	}
	return r.claimedTurnRowID, r.claimedGeneration
}

// Resume claims before notifying, and checks the current owner at each handoff.
func (r *Recovery) Resume(ctx context.Context, logger *zap.Logger, authorized func(context.Context) bool,
	announce func(context.Context, RecoveryProgress) (RecoveryProgress, error), turn func(context.Context)) {
	if ctx.Err() != nil || !authorized(ctx) {
		r.logResumeSkipped(ctx, "claim")
		return
	}
	progress, claimed, err := r.Claim(ctx)
	if err != nil {
		r.log(ctx, "claim", "failed", zap.Error(err))
		logger.Warn("Claim restart recovery failed", zap.Error(err))
		return
	}
	if !claimed {
		r.log(ctx, "claim", "no_marker")
		return
	}
	r.pendingDispatch, r.progress = true, progress
	r.claimedTurnRowID = progress.InterruptedTurnRowID
	r.claimedGeneration = progress.InterruptedGeneration
	r.log(ctx, "claim", "claimed", zap.String("previous_notice_message_id", progress.MessageID))
	if ctx.Err() != nil {
		r.logResumeSkipped(ctx, "restart_notice")
		return
	}
	if !authorized(ctx) {
		if ctx.Err() == nil {
			r.pendingDispatch = false
		}
		r.logResumeSkipped(ctx, "restart_notice")
		return
	}
	receipt, err := announce(ctx, progress)
	if err == nil {
		r.progress = receipt
	} else if ctx.Err() == nil {
		logger.Warn("Restart progress was not acknowledged")
	}
	switch {
	case err == nil && receipt.MessageID != "":
		r.log(ctx, "restart_notice", "acknowledged", zap.String("message_id", receipt.MessageID))
	case err != nil:
		// Transport errors may embed the authenticated Bot API URL.
		r.log(ctx, "restart_notice", "unconfirmed", zap.String("reason", "delivery_error"))
	default:
		r.log(ctx, "restart_notice", "unconfirmed", zap.String("reason", "missing_receipt"))
	}
	if ctx.Err() != nil {
		r.logResumeSkipped(ctx, "resume_dispatch")
		return
	}
	if !authorized(ctx) {
		if ctx.Err() == nil {
			r.pendingDispatch = false
		}
		r.logResumeSkipped(ctx, "resume_dispatch")
		return
	}
	r.pendingDispatch = false
	r.log(ctx, "resume_dispatch", "dispatched")
	turn(ctx)
}

func (r *Recovery) logResumeSkipped(ctx context.Context, stage string) {
	reason := "not_authorized_or_not_owner"
	if ctx.Err() != nil {
		reason = "context_canceled"
	}
	r.log(ctx, stage, "skipped", zap.String("reason", reason))
}

// Stop persists intent before attempting best-effort progress under the shared
// output budget. The local SQLite write also records requests that time out
// at the end of that budget.
func (r *Recovery) Stop(ctx context.Context, dropped []string, version string, logger *zap.Logger,
	publish func(context.Context, []string) ShutdownNoticeResult) {
	if !IsShutdown(ctx) {
		return
	}
	if r.Interrupted {
		dropped = append([]string{ShutdownProgressWithVersion(version)}, dropped...)
	}
	if len(dropped) == 0 && !r.pendingDispatch {
		return
	}
	local := context.WithoutCancel(ctx)
	if r.Save != nil {
		fields := []zap.Field{zap.Bool("interrupted", r.Interrupted), zap.Bool("requeued_before_dispatch", r.pendingDispatch)}
		if r.Interrupted && r.InterruptedTurnID != "" {
			fields = append(fields, zap.String("interrupted_turn_id", r.InterruptedTurnID))
		}
		marker := r.progress
		switch {
		case r.Interrupted:
			marker.InterruptedTurnRowID = r.InterruptedTurnRowID
		case r.pendingDispatch:
			marker.InterruptedTurnRowID = r.claimedTurnRowID
		default:
			marker.InterruptedTurnRowID = 0
		}
		if err := r.Save(local, marker); err != nil {
			r.log(local, "save_marker", "failed", append(fields, zap.Error(err))...)
			logger.Warn("Save shutdown recovery failed", zap.Error(err))
			return
		}
		r.log(local, "save_marker", "saved", fields...)
	}
	if len(dropped) == 0 {
		return
	}
	output := ShutdownGrace(ctx)
	if output.Err() != nil {
		r.log(local, "shutdown_notice", "unconfirmed", zap.String("reason", "shutdown_output_ended"),
			zap.Int("confirmed_lines", 0), zap.Int("unconfirmed_lines", len(dropped)))
		return
	}
	result := publish(output, dropped)
	progress := result.Receipt
	if progress.MessageID == "" {
		r.log(local, "shutdown_notice", "unconfirmed", zap.Int("confirmed_lines", 0), zap.Int("unconfirmed_lines", len(dropped)))
		return
	}
	outcome := "acknowledged"
	if result.ConfirmedLines < len(dropped) {
		outcome = "partially_acknowledged"
	}
	r.log(local, "shutdown_notice", outcome, zap.String("message_id", progress.MessageID),
		zap.Int("confirmed_lines", result.ConfirmedLines), zap.Int("unconfirmed_lines", len(dropped)-result.ConfirmedLines))
	if r.RecordProgress != nil {
		if err := r.RecordProgress(local, progress); err != nil {
			logger.Warn("Save shutdown progress receipt failed", zap.Error(err))
		}
	}
}

func DroppedInputLine(text string) string {
	return "🟠 已丢弃消息「" + text + "」"
}

// ErrProgressUnavailable permits a fresh notice when the old message cannot
// be edited, for example when its payload no longer fits the channel limit.
var ErrProgressUnavailable = errors.New("previous progress cannot be edited")

type RecoveryProgressSender func(context.Context, string, string) (RecoveryProgress, error)

// PublishRecoveryProgress appends to an acknowledged message when possible.
// The channel decides which edit failures permit a new notice.
func PublishRecoveryProgress(ctx context.Context, previous RecoveryProgress, text string,
	send RecoveryProgressSender, canFallback func(error) bool) (RecoveryProgress, error) {
	if previous.MessageID != "" && previous.Text != "" {
		progress, err := send(ctx, previous.MessageID, previous.Text+"\n"+text)
		if err == nil || !errors.Is(err, ErrProgressUnavailable) && !canFallback(err) {
			return progress, err
		}
	}
	if err := ctx.Err(); err != nil {
		return RecoveryProgress{}, err
	}
	return send(ctx, "", text)
}
