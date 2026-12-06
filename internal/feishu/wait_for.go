package feishu

import (
	"context"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

const maxWaitFollowUps = 8

func (in incoming) followUpText() bool {
	return !in.image && in.text != "" && (in.group || in.privateAuthorized)
}

// The worker owns the head throughout the turn. Admission can only append,
// so the source can take the observed head at the next provider checkpoint.
func (turn queuedTurnContext) withTimerWait(ctx context.Context, scope sqlite.FeishuScope, bound *sqlite.ScopedFeishuTickers, canManage *bool) context.Context {
	return turn.withTimerWaitAndShell(ctx, scope, bound, canManage, nil)
}

func (turn queuedTurnContext) withTimerWaitAndShell(ctx context.Context, scope sqlite.FeishuScope, bound *sqlite.ScopedFeishuTickers, canManage, canBackground *bool) context.Context {
	if turn.inbox == nil || turn.scope != scope {
		return ctx
	}
	q, l := turn.inbox, turn.lane
	textReady, timerReady, timerObserved := false, false, false
	if bound != nil {
		ctx = conversation.WithRecordedFeishuTickerSource(ctx, func(ctx context.Context, key conversation.Key, id int64, limit int) (string, error) {
			if !timerReady {
				return "", nil
			}
			q.mu.Lock()
			wake := l.waiting[0].timer
			q.mu.Unlock()
			if wake == nil || wake.mapping.Key != key || wake.mapping.Scope != scope {
				return "", nil
			}
			input, err := bound.ClaimTurnInputs(ctx, key, id, limit)
			if err == nil {
				timerReady = false
				if input != "" && canBackground != nil {
					*canBackground = false
				}
			}
			// Keep the wake at the head. It can retry an unclaimed batch after the
			// current turn, and text behind it cannot overtake it.
			return input, err
		})
	}
	// Provider tool dispatch and source calls are serial within a reply.
	ctx = conversation.WithFollowUpSource(ctx, func() ([]string, error) {
		if !textReady {
			return nil, nil
		}
		textReady = false
		q.mu.Lock()
		defer q.mu.Unlock()
		if err := turn.Err(); err != nil {
			return nil, err
		}
		in := l.pop().message
		q.pending--
		l.consumed = append(l.consumed, in.id)
		if in.quotedTimer {
			if canManage != nil {
				*canManage = false
			}
			if canBackground != nil {
				*canBackground = false
			}
		}
		return []string{in.text}, nil
	})
	return tools.WithFeishuWait(ctx, bound != nil, func(waitCtx context.Context) tools.WaitReason {
		for waitCtx.Err() == nil {
			q.mu.Lock()
			var head laneWork
			if len(l.waiting) > 0 {
				head = l.waiting[0]
			}
			q.mu.Unlock()
			if bound != nil && head.timer != nil && !timerObserved {
				return tools.WaitTicker
			}
			if !textReady && len(l.consumed) < maxWaitFollowUps && head.timer == nil && head.message.followUpText() {
				return tools.WaitFollowUp
			}
			select {
			case <-waitCtx.Done():
			case <-l.arrived:
			}
		}
		return ""
	}, func(reason tools.WaitReason) {
		switch reason {
		case tools.WaitFollowUp:
			textReady = true
		case tools.WaitTicker:
			timerReady, timerObserved = true, true
		}
	})
}
