package feishu

import (
	"context"
	"slices"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

const maxFollowUps = 8

func (in incoming) followUpText() bool {
	return in.command == "" && !in.image && in.text != "" && (in.group || in.privateAuthorized)
}

type turnInputOptions struct {
	bound                    turnTickers
	canManage, canBackground *bool
	claimed                  func() bool
	report                   func([]string)
}

func (work laneWork) followUpText() bool {
	return work.timer == nil && work.shell == nil && work.message.followUpText()
}

// The worker owns the head throughout the turn. Admission can only append.
func (turn queuedTurnContext) withTurnInput(ctx context.Context, scope sqlite.FeishuScope, opts turnInputOptions) context.Context {
	if turn.inbox == nil || turn.scope != scope {
		return ctx
	}
	q, l := turn.inbox, turn.lane
	timerReady, timerObserved := false, false
	if bound := opts.bound; bound != nil {
		ctx = conversation.WithRecordedFeishuTickerSource(ctx, func(ctx context.Context, key conversation.Key, id int64, limit int) (string, error) {
			if !timerReady {
				return "", nil
			}
			q.mu.Lock()
			var wake *tickerWake
			if len(l.waiting) != 0 {
				wake = l.waiting[0].timer
			}
			q.mu.Unlock()
			if wake == nil || wake.mapping.Key != key || wake.mapping.Scope != scope {
				return "", nil
			}
			input, err := bound.ClaimTurnInputs(ctx, key, id, limit)
			if err == nil {
				timerReady = false
				if input != "" && opts.canBackground != nil {
					*opts.canBackground = false
				}
			}
			// Keep the wake at the head. It can retry an unclaimed batch after the
			// current turn, and text behind it cannot overtake it.
			return input, err
		})
	}
	// Provider tool dispatch and source calls are serial within a reply.
	eligible := func() bool {
		return (opts.claimed == nil || opts.claimed()) &&
			len(l.consumed) < maxFollowUps && len(l.waiting) != 0 && l.waiting[0].followUpText()
	}
	var batchIDs []string
	ctx = conversation.WithUserInputFollowUpSource(ctx, func() ([]conversation.UserInput, error) {
		q.mu.Lock()
		defer q.mu.Unlock()
		if err := turn.Err(); err != nil {
			return nil, err
		}
		batchIDs = batchIDs[:0]
		var batch []conversation.UserInput
		for eligible() {
			in := l.pop().message
			q.pending--
			l.consumed = append(l.consumed, in.id)
			batchIDs = append(batchIDs, in.id)
			batch = append(batch, conversation.UserInput{Text: in.text, NativeReplyID: in.questionParent})
			if in.quotedTimer {
				if opts.canManage != nil {
					*opts.canManage = false
				}
				if opts.canBackground != nil {
					*opts.canBackground = false
				}
			}
		}
		return batch, nil
	})
	if opts.report != nil {
		ctx = conversation.WithFollowUpObserver(ctx, func() { opts.report(batchIDs) })
	}
	return tools.WithFeishuWait(ctx, opts.bound != nil, func(waitCtx context.Context) tools.WaitReason {
		for waitCtx.Err() == nil {
			q.mu.Lock()
			text := eligible()
			timer := opts.bound != nil && !timerObserved && len(l.waiting) != 0 && l.waiting[0].timer != nil
			command := slices.ContainsFunc(l.waiting, func(work laneWork) bool { return work.message.command != "" })
			q.mu.Unlock()
			if text {
				return tools.WaitFollowUp
			}
			if command {
				return tools.WaitCommand
			}
			if timer {
				return tools.WaitTicker
			}
			select {
			case <-waitCtx.Done():
			case <-l.arrived:
			}
		}
		return ""
	}, func(reason tools.WaitReason) {
		if reason == tools.WaitTicker {
			timerReady, timerObserved = true, true
		}
	})
}
