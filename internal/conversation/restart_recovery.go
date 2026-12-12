package conversation

import (
	"context"
	"errors"

	"go.uber.org/zap"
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
}

// Recovery owns the restart handoff for one serial conversation worker.
type Recovery struct {
	Save           func(context.Context, RecoveryProgress) error
	RecordProgress func(context.Context, RecoveryProgress) error
	Claim          func(context.Context) (RecoveryProgress, bool, error)

	Interrupted     bool
	pendingDispatch bool
	progress        RecoveryProgress
}

// Resume claims before notifying, and checks the current owner at each handoff.
func (r *Recovery) Resume(ctx context.Context, logger *zap.Logger, authorized func(context.Context) bool,
	announce func(context.Context, RecoveryProgress) (RecoveryProgress, error), turn func(context.Context)) {
	if ctx.Err() != nil || !authorized(ctx) {
		return
	}
	progress, claimed, err := r.Claim(ctx)
	if err != nil {
		logger.Warn("Claim restart recovery failed", zap.Error(err))
		return
	}
	if !claimed {
		return
	}
	r.pendingDispatch, r.progress = true, progress
	if ctx.Err() != nil {
		return
	}
	if !authorized(ctx) {
		if ctx.Err() == nil {
			r.pendingDispatch = false
		}
		return
	}
	if receipt, err := announce(ctx, progress); err == nil {
		r.progress = receipt
	} else if ctx.Err() == nil {
		logger.Warn("Restart progress was not acknowledged")
	}
	if ctx.Err() != nil {
		return
	}
	if !authorized(ctx) {
		if ctx.Err() == nil {
			r.pendingDispatch = false
		}
		return
	}
	r.pendingDispatch = false
	turn(ctx)
}

// Stop persists intent before attempting best-effort progress under the shared
// output budget. The local SQLite write also records requests that time out
// at the end of that budget.
func (r *Recovery) Stop(ctx context.Context, dropped []string, version string, logger *zap.Logger,
	publish func(context.Context, []string) RecoveryProgress) {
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
		if err := r.Save(local, r.progress); err != nil {
			logger.Warn("Save shutdown recovery failed", zap.Error(err))
			return
		}
	}
	if len(dropped) == 0 || ShutdownGrace(ctx).Err() != nil {
		return
	}
	if progress := publish(ShutdownGrace(ctx), dropped); progress.MessageID != "" && r.RecordProgress != nil {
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
