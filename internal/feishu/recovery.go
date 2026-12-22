package feishu

import (
	"context"
	"slices"
	"strings"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/turnprogress"
)

func (b bot) loadRestartWork(ctx context.Context, q *inbox) {
	candidates, err := b.storage.RestartCandidates(ctx, feishuIdentity(feishuScope{
		AppID: b.cfg.AppID, UserOpenID: b.cfg.UserOpenID,
	}), b.authorizeIdentity)
	if err != nil {
		if ctx.Err() == nil {
			b.logger.Warn("Load Feishu restart markers failed")
		}
		return
	}
	for len(candidates) != 0 {
		candidates = slices.DeleteFunc(candidates, func(candidate sqlite.Identity) bool {
			return q.tryAdmitRestart(ctx, scopeFromIdentity(candidate))
		})
		if len(candidates) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-q.capacity:
		}
	}
}

func (b bot) restartNotice(ctx context.Context, scope feishuScope, previous conversation.RecoveryProgress) (conversation.RecoveryProgress, error) {
	return b.publishRecovery(ctx, scope, previous, conversation.RestartProgressWithVersion(b.telemetry.BuildVersion))
}

func (b bot) publishRecovery(ctx context.Context, scope feishuScope, previous conversation.RecoveryProgress, text string) (conversation.RecoveryProgress, error) {
	if err := b.authorizeIdentity(ctx, feishuIdentity(scope)); err != nil {
		return conversation.RecoveryProgress{}, err
	}
	if b.cards == nil || b.cards.createTimer == nil {
		return conversation.RecoveryProgress{}, errPostUnconfirmed
	}
	at := time.Now()
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = turnprogress.Timestamp(at, line)
	}
	return conversation.PublishRecoveryProgress(ctx, previous, strings.Join(lines, "\n"),
		func(ctx context.Context, id, text string) (conversation.RecoveryProgress, error) {
			if err := b.authorizeIdentity(ctx, feishuIdentity(scope)); err != nil {
				return conversation.RecoveryProgress{}, err
			}
			request, cancel := context.WithTimeout(ctx, progressTimeout)
			defer cancel()
			if id != "" {
				if !messageID.MatchString(id) || b.cards.update == nil || len(text) > 10000 {
					return conversation.RecoveryProgress{}, conversation.ErrProgressUnavailable
				}
				err := b.cards.update(request, id, text)
				return conversation.RecoveryProgress{MessageID: id, Text: text}, err
			}
			id, err := b.cards.createTimer(request, scope.ChatID, "recovery:"+generatedid.New(generatedid.Turn), text)
			return conversation.RecoveryProgress{MessageID: id, Text: text}, err
		}, func(error) bool { return true })
}

func (b bot) stopLane(ctx context.Context, scope feishuScope, recovery *conversation.Recovery, previous conversation.RecoveryProgress, dropped []string) {
	recovery.Stop(ctx, dropped, b.telemetry.BuildVersion, b.logger, func(ctx context.Context, lines []string) conversation.ShutdownNoticeResult {
		receipt, err := b.publishRecovery(ctx, scope, previous, strings.Join(lines, "\n"))
		if err != nil {
			b.logger.Warn("Feishu shutdown progress was not acknowledged")
			return conversation.ShutdownNoticeResult{}
		}
		return conversation.ShutdownNoticeResult{Receipt: receipt, ConfirmedLines: len(lines)}
	})
}

func appendFeishuDropped(lines []string, in incoming) []string {
	if in.pendingID != 0 {
		return lines
	} // The journal survives stopping the lane.

	text := in.text
	if in.command != "" {
		text = string(in.command)
	}
	if text == "" {
		text = "消息"
		if in.image {
			text = "图片"
		}
	}
	count := 0
	for index := range text {
		if count == 8 {
			return append(lines, conversation.DroppedInputLine(text[:index]+"…"))
		}
		count++
	}
	return append(lines, conversation.DroppedInputLine(text))
}

type laneRecovery struct {
	handoff     *conversation.Recovery
	turnID      string
	interrupted bool
	progress    conversation.RecoveryProgress
	dropped     []string
}

func (turn queuedTurnContext) observeShutdown(ctx context.Context, completed *bool) {
	if turn.recovery != nil && conversation.IsShutdown(ctx) && !*completed {
		turn.recovery.interrupted = true
	}
}

func (turn queuedTurnContext) owns(ctx context.Context, scope feishuScope) bool {
	if turn.inbox == nil || turn.scope != scope || ctx.Err() != nil {
		return false
	}
	q := turn.inbox
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.intake.Err() != nil {
		// Observe shutdown before refusing a claimed handoff so it can be
		// restored even if the service cancellation callback has not run.
		if q.observeStop != nil {
			q.observeStop()
		}
		return false
	}
	return q.ctx.Err() == nil && q.lanes[scope] == turn.lane
}

func (b bot) recoveryTurnCards(scope feishuScope, turnID string) *progressCards {
	if b.cards == nil || b.cards.createTimer == nil {
		return nil
	}
	return &progressCards{
		create: func(ctx context.Context, _, _ string, segment int, text string) (string, error) {
			return b.cards.createTimer(ctx, scope.ChatID, progressKey("restart-progress:"+turnID, segment), text)
		},
		update: b.cards.update,
	}
}
