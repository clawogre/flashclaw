package feishu

import (
	"context"
	"errors"
	"slices"
	"strings"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

func (in incoming) followUpText() bool {
	return in.command == "" && in.postNotice == "" && !in.image && (in.download != nil || !in.hasFileCandidate() && in.text != "") && (in.group || in.privateAuthorized)
}

func (in incoming) followUpImage() bool {
	return in.command == "" && in.postNotice == "" && in.image && (in.group || in.privateAuthorized)
}

type turnInputOptions struct {
	pendingID          int64
	checkpointOnly     bool
	reportCompact      func(error)
	bound              *scopedTurnTickers
	claimed            func() bool
	report             func([]string)
	inspectFile        func(context.Context, incoming) incoming
	loadImages         func(context.Context, incoming) ([]string, error)
	reportImageFailure func(incoming)
	reportFileFailure  func(incoming)
	observeFollowUp    func(incoming)
	observeSavedInput  func(incoming)
}

func (work laneWork) followsUp(allowImages bool) bool {
	return work.timer == nil && work.shell == nil &&
		(work.message.followUpText() || allowImages && work.message.followUpImage())
}

// pendingTimer excludes the timer currently executing in this lane.
func (l *lane) pendingTimer() *tickerWake {
	for _, scheduled := range l.wakes {
		if scheduled.work.timer != nil {
			return scheduled.work.timer
		}
	}
	return nil
}

func (l *lane) leadingSelectionEdits() int {
	for i, work := range l.waiting {
		if click := work.message.questionClick; click == nil || click.submits() {
			return i
		}
	}
	return len(l.waiting)
}

// The worker owns the head throughout the turn. Admission can only append.
func (turn queuedTurnContext) withTurnInput(ctx context.Context, scope feishuScope, opts turnInputOptions) context.Context {
	if turn.inbox == nil || turn.scope != scope {
		return ctx
	}
	ctx = tools.WithAttachmentQuery(ctx, turn.downloads)
	q, l := turn.inbox, turn.lane
	var pendingReceipts *conversation.PendingInputReceipts
	if q.journal != nil {
		ctx, pendingReceipts = conversation.WithPendingInputReceipts(ctx, q.journal(scope).Acknowledge)
		pendingReceipts.Include(opts.pendingID)
	}
	timerReady, timerObserved := false, false
	if bound := opts.bound; bound != nil {
		ctx = conversation.WithRecordedFeishuTickerSource(ctx, func(ctx context.Context, key conversation.Key, id int64, limit int) (string, error) {
			if !timerReady {
				return "", nil
			}
			q.mu.Lock()
			wake := l.pendingTimer()
			q.mu.Unlock()
			if wake == nil || wake.mapping.Key != key || wake.mapping.Scope != scope {
				return "", nil
			}
			input, err := bound.ClaimTurnInputs(ctx, key, id, limit)
			if err == nil {
				timerReady = false
			}
			// Keep the standalone wake scheduled in case more events remain.
			return input, err
		})
	}
	// Provider tool dispatch and source calls are serial within a reply.
	separate := func(in incoming) bool {
		if q.questions == nil {
			return false
		}
		return in.questionClick.submits() || q.questions.separateText(scope, in)
	}
	headSeparate := func() bool {
		return len(l.waiting) != 0 && separate(l.waiting[0].message)
	}
	canTake := func() bool {
		return (opts.claimed == nil || opts.claimed()) &&
			len(l.waiting) != 0
	}
	commandPending := func() bool {
		return slices.ContainsFunc(l.waiting, func(work laneWork) bool { return work.message.command != "" })
	}
	fileCheckPending := func() bool {
		return opts.inspectFile != nil && canTake() && l.waiting[0].message.download == nil && l.waiting[0].message.pendingFileCheck() && !headSeparate()
	}
	// Only the lane worker commits the lookup result. Admission can only append.
	// Return true if the head was discarded and the next item needs checking.
	applyFileCheck := func(in incoming) bool {
		if in.discardUnverifiedFileQuote() && opts.reportFileFailure != nil {
			// The reporter schedules delivery without performing I/O here.
			opts.reportFileFailure(in)
		}
		// A committed file receipt covers its caption as well as its attachment.
		if errors.Is(in.fileErr, errFileAlreadyReceived) || (!in.hasFileCandidate() && in.fileErr == nil && in.text == "") {
			l.pop()
			q.pending--
			q.complete(admissionKey{scope: scope, id: in.id})
			return true
		}
		l.waiting[0].message = in
		return false
	}
	// Lookups only read a snapshot of the head. The lane worker applies ready
	// results, so neither admission nor a model checkpoint waits on Feishu I/O.
	var fileChecked chan incoming
	var cancelFileCheck context.CancelFunc
	var fileCheckID, skippedFileCheck string
	startFileCheck := func() {
		in := l.waiting[0].message
		lookupCtx, cancel := context.WithCancel(turn.Context)
		result := make(chan incoming, 1)
		fileChecked, cancelFileCheck, fileCheckID = result, cancel, in.id
		go func() { result <- opts.inspectFile(lookupCtx, in) }()
	}
	clearFileCheck := func() {
		cancelFileCheck()
		fileChecked = nil
	}
	followUp := func(work laneWork) bool {
		return work.followsUp(opts.loadImages != nil)
	}
	eligible := func() bool {
		return canTake() && followUp(l.waiting[0]) && !headSeparate()
	}
	// Observe the next input without applying selection edits or claiming work.
	queuedBehindSelectionEdits := func() bool {
		if q.questions == nil {
			return false
		}
		i := l.leadingSelectionEdits()
		if i == 0 || i == len(l.waiting) {
			return false
		}
		work := l.waiting[i]
		return separate(work.message) || (followUp(work) && canTake())
	}
	ctx, markCompact := conversation.WithBatchCompact(ctx, opts.reportCompact)
	var batchIDs []string
	var savedCandidates []incoming
	logCtx := ctx // Includes the model turn ID, unlike the lane's base context.
	take := func() ([]incoming, error) {
		var selected []queuedMessageEvent
		q.mu.Lock()
		defer func() {
			q.mu.Unlock()
			for _, event := range selected {
				event.write(logCtx)
			}
		}()
		if err := turn.Err(); err != nil {
			return nil, err
		}
		batchIDs = batchIDs[:0]
		savedCandidates = savedCandidates[:0]
		var batch []incoming
		appendInput := func(in incoming) {
			selected = append(selected, q.messageEvent(scope, in.id, "dispatch", "selected_for_follow_up"))
			batchIDs = append(batchIDs, in.id)
			if opts.observeFollowUp != nil {
				opts.observeFollowUp(in)
			}
			if opts.observeSavedInput != nil && strings.TrimSpace(in.text) != "" {
				savedCandidates = append(savedCandidates, in)
			}
			pendingReceipts.Include(in.pendingID)
			batch = append(batch, in)
		}
		if turn.compactBatch != nil {
			markCompact()
			for _, in := range *turn.compactBatch {
				appendInput(in)
			}
			turn.compactBatch = nil
			return batch, nil
		}
		for turn.Err() == nil {
			if canTake() && l.waiting[0].message.command == chatcommands.Compact {
				in := l.pop().message
				q.pending--
				l.consumed = append(l.consumed, in.id)
				markCompact()
				continue
			}
			select {
			case in := <-fileChecked:
				clearFileCheck()
				if turn.Err() == nil && applyFileCheck(in) {
					continue
				}
			default:
				if fileChecked == nil && fileCheckPending() && l.waiting[0].message.id != skippedFileCheck && !commandPending() {
					startFileCheck()
				}
			}
			if turn.Err() != nil || !eligible() {
				break
			}
			in := l.pop().message
			q.pending--
			l.consumed = append(l.consumed, in.id)
			appendInput(in)
		}
		return batch, nil
	}
	ctx = conversation.WithUserInputFollowUpSource(ctx, func() ([]conversation.UserInput, error) {
		batch, err := take()
		if err != nil || len(batch) == 0 {
			return nil, err
		}
		// The batch is detached: media I/O must not block admission or /new.
		inputs := make([]conversation.UserInput, 0, len(batch))
		for _, in := range batch {
			input := conversation.UserInput{Text: in.modelText(), NativeReplyID: in.nativeReplyID, Authored: in.authoredInput()}
			if in.image && opts.loadImages != nil {
				ids, err := opts.loadImages(logCtx, in)
				if err := logCtx.Err(); err != nil {
					return nil, err
				}
				if err != nil || len(ids) == 0 {
					input.Text = strings.TrimSpace(input.Text + "\n" + followUpMissingImage)
					if opts.reportImageFailure != nil {
						opts.reportImageFailure(in)
					}
				} else {
					input.ImageIDs = ids
				}
			}
			inputs = append(inputs, input)
		}
		return inputs, logCtx.Err()
	})
	if opts.report != nil || opts.observeSavedInput != nil {
		ctx = conversation.WithFollowUpObserver(ctx, func() {
			for _, in := range savedCandidates {
				opts.observeSavedInput(in)
			}
			if opts.report != nil {
				opts.report(batchIDs)
			}
		})
	}
	waitForInput := func(waitCtx context.Context, explicit bool) tools.WaitReason {
		for waitCtx.Err() == nil && turn.Err() == nil {
			q.mu.Lock()
			// Queries leave selection edits queued for normal lane processing.
			if explicit && len(l.waiting) != 0 && q.questions != nil {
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
			case headSeparate():
				reason = tools.WaitQueuedTurn
			case commandPending():
				reason = tools.WaitCommand
			case !explicit && queuedBehindSelectionEdits():
				reason = tools.WaitQueuedTurn
			case opts.bound != nil && !timerObserved && l.pendingTimer() != nil:
				reason = tools.WaitTicker
			case fileChecked == nil && fileCheckPending() && (explicit || l.waiting[0].message.id != skippedFileCheck):
				startFileCheck()
			}
			q.mu.Unlock()
			if reason != "" {
				return reason
			}
			select {
			case <-waitCtx.Done():
			case <-turn.Done():
			case <-l.arrived:
			case in := <-fileChecked:
				q.mu.Lock()
				switch {
				case waitCtx.Err() == nil && turn.Err() == nil:
					clearFileCheck()
					applyFileCheck(in)
				case explicit:
					clearFileCheck()
					skippedFileCheck = fileCheckID
				default:
					// Keep the result available for the next ordinary checkpoint.
					fileChecked <- in
				}
				q.mu.Unlock()
			}
		}
		return ""
	}
	if opts.checkpointOnly {
		// Shell completion turns gain queued input at request boundaries without
		// advertising a new tool. query_command can still wake on user input.
		return tools.WithTurnInputObserver(ctx, func(ctx context.Context) tools.WaitReason { return waitForInput(ctx, false) })
	}
	return tools.WithFeishuWait(ctx, opts.bound != nil, func(waitCtx context.Context) tools.WaitReason {
		defer func() {
			if fileChecked != nil {
				// Leave the unchecked head in place. Only a new explicit
				// wait (or its own turn) may retry this interrupted lookup.
				skippedFileCheck = fileCheckID
				clearFileCheck()
			}
		}()
		return waitForInput(waitCtx, true)
	}, func(queryCtx context.Context) tools.WaitReason {
		return waitForInput(queryCtx, false)
	}, func(reason tools.WaitReason) {
		if reason == tools.WaitTicker {
			timerReady, timerObserved = true, true
		}
	})
}
