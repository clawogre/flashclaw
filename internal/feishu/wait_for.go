package feishu

import (
	"context"
	"slices"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

const maxFollowUps = 8

func (in incoming) followUpText() bool {
	return in.command == "" && !in.image && !in.hasFileCandidate() && in.text != "" && (in.group || in.privateAuthorized)
}

type turnInputOptions struct {
	bound             *scopedTurnTickers
	canManage         *bool
	claimed           func() bool
	report            func([]string)
	resolveQuote      func(context.Context, incoming) incoming
	reportFileFailure func(incoming)
}

func (work laneWork) followUpText() bool {
	return work.timer == nil && work.shell == nil && work.message.followUpText()
}

// The worker owns the head throughout the turn. Admission can only append.
func (turn queuedTurnContext) withTurnInput(ctx context.Context, scope feishuScope, opts turnInputOptions) context.Context {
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
			}
			// Keep the wake at the head. It can retry an unclaimed batch after the
			// current turn, and text behind it cannot overtake it.
			return input, err
		})
	}
	// Provider tool dispatch and source calls are serial within a reply.
	separate := func() bool {
		if len(l.waiting) == 0 || q.questions == nil {
			return false
		}
		in := l.waiting[0].message
		return in.questionClick.submits() || q.questions.separateText(scope, in)
	}
	canTake := func() bool {
		return (opts.claimed == nil || opts.claimed()) &&
			len(l.consumed) < maxFollowUps && len(l.waiting) != 0
	}
	commandPending := func() bool {
		return slices.ContainsFunc(l.waiting, func(work laneWork) bool { return work.message.command != "" })
	}
	quotePending := func() bool {
		return opts.resolveQuote != nil && canTake() && l.waiting[0].message.unresolvedFileQuote() && !separate()
	}
	// Only the lane worker commits the lookup result. Admission can only append.
	// Return true if the head was discarded and the next item needs checking.
	applyQuote := func(in incoming) bool {
		if in.discardUnverifiedFileQuote() && opts.reportFileFailure != nil {
			// The reporter schedules delivery without performing I/O here.
			opts.reportFileFailure(in)
		}
		if !in.hasFileCandidate() && in.fileErr == nil && in.text == "" {
			l.pop()
			q.pending--
			q.complete(admissionKey{scope: scope, id: in.id})
			return true
		}
		l.waiting[0].message = in
		return false
	}
	eligible := func() bool {
		return canTake() && l.waiting[0].followUpText() && !separate()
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
		for turn.Err() == nil {
			// After a command wakes wait_for, don't block its next model
			// checkpoint by immediately retrying the interrupted lookup.
			if quotePending() && !commandPending() {
				in := l.waiting[0].message
				q.mu.Unlock()
				in = opts.resolveQuote(turn.Context, in)
				q.mu.Lock()
				if turn.Err() != nil {
					break
				}
				if applyQuote(in) {
					continue
				}
			}
			if turn.Err() != nil || !eligible() {
				break
			}
			in := l.pop().message
			q.pending--
			l.consumed = append(l.consumed, in.id)
			batchIDs = append(batchIDs, in.id)
			batch = append(batch, conversation.UserInput{Text: in.text, NativeReplyID: in.questionParent})
			if in.quotedTimer && opts.canManage != nil {
				*opts.canManage = false
			}
		}
		return batch, nil
	})
	if opts.report != nil {
		ctx = conversation.WithFollowUpObserver(ctx, func() { opts.report(batchIDs) })
	}
	return tools.WithFeishuWait(ctx, opts.bound != nil, func(waitCtx context.Context) tools.WaitReason {
		lookupCtx, cancelLookup := context.WithCancel(waitCtx)
		defer cancelLookup()
		var quoteReady chan incoming
		for waitCtx.Err() == nil && turn.Err() == nil {
			q.mu.Lock()
			if len(l.waiting) != 0 && q.questions != nil {
				if click := l.waiting[0].message.questionClick; click != nil && !click.submits() {
					// The lane worker may apply a selection without dispatching a turn.
					// Release the admission lock before editing the card.
					in := l.pop().message
					q.pending--
					q.mu.Unlock()
					// An accepted click belongs to the lane, not to this wait deadline.
					q.questions.route(turn, scope, &in)
					continue
				}
			}
			var reason tools.WaitReason
			switch {
			case eligible():
				reason = tools.WaitFollowUp
			case separate():
				reason = tools.WaitQueuedTurn
			case commandPending():
				reason = tools.WaitCommand
			case opts.bound != nil && !timerObserved && len(l.waiting) != 0 && l.waiting[0].timer != nil:
				reason = tools.WaitTicker
			case quoteReady == nil && quotePending():
				// Check arrivals while Feishu resolves the head. The lookup
				// cannot mutate the queue or block publishing its result.
				quoteReady = make(chan incoming, 1)
				go func(in incoming, result chan<- incoming) {
					result <- opts.resolveQuote(lookupCtx, in)
				}(l.waiting[0].message, quoteReady)
			}
			q.mu.Unlock()
			if reason != "" {
				return reason
			}
			select {
			case <-waitCtx.Done():
			case <-turn.Done():
			case <-l.arrived:
			case in := <-quoteReady:
				quoteReady = nil
				q.mu.Lock()
				if waitCtx.Err() == nil && turn.Err() == nil {
					applyQuote(in)
				}
				q.mu.Unlock()
			}
		}
		return ""
	}, func(reason tools.WaitReason) {
		if reason == tools.WaitTicker {
			timerReady, timerObserved = true, true
		}
	})
}
