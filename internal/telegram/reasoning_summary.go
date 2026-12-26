package telegram

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/turnprogress"
)

const (
	reasoningSummaryMaxLines       = turnprogress.MaxSummaryLines
	turnProgressMaxUTF16           = turnprogress.MaxUTF16
	turnProgressQueueLines         = 256
	reasoningSummaryEditInterval   = time.Second
	reasoningSummaryRequestTimeout = 3 * time.Second
	reasoningSummaryFinishTimeout  = turnprogress.FinishTimeout
)

type progressSegment struct {
	reportLine             func(progressLine)
	reportSummary          func(string)
	reportPublicSummary    func(string, servicelog.PublicSummary)
	reportToolRoundText    func(string)
	reportActivity         func(string, string)
	reportInvalidTool      func(string, string)
	reportSilentCompletion func(string)
	reportCompaction       func(conversation.CompactionProgress)
	finish                 func() summaryDelivery
}

func (p *progressSegment) observe(ctx context.Context) context.Context {
	// Follow-ups replace the active segment while the model keeps this context.
	// Resolve model and tool reports at delivery, keeping compaction on the initial segment.
	observed := turnprogress.Observe(ctx, nil,
		func(text string) { p.reportToolRoundText(text) },
		func(name, detail string) { p.reportActivity(name, detail) },
		func(name, args string) { p.reportInvalidTool(name, args) },
		p.reportCompaction,
	)
	return conversation.WithPublicSummarySink(observed, func(text string, ref servicelog.PublicSummary) { p.reportPublicSummary(text, ref) })
}

// startTurnProgress coalesces progress for a turn. Its context outlives
// inference so finish can flush the display.
func startTurnProgress(ctx context.Context, b *bot.Bot, k conversation.Key) progressSegment {
	return startProgressSegment(ctx, b, k, nil, "", true)
}

func startProgressSegment(ctx context.Context, b *bot.Bot, k conversation.Key, previous <-chan struct{}, initialLine string, attachTickers bool) progressSegment {
	workerCtx, cancel := context.WithCancel(ctx)
	lines := make(chan progressLine, turnProgressQueueLines)
	silentCompletion := make(chan progressLine, 1)
	finishing := make(chan struct{})
	done := make(chan struct{})
	telemetry := newSummaryTelemetry()
	var queueMu sync.Mutex
	stopped := false
	queueAt := func(at time.Time, line progressLine) {
		if line.ticker == nil {
			if !line.summary {
				line.text = turnprogress.SingleLine(line.text)
			}
			line.text = turnprogress.Timestamp(at, line.text)
			for i, segment := range line.segments {
				line.segments[i] = turnprogress.Timestamp(at, segment)
			}
		} else {
			line.at = at
		}
		// Serialize admission with finishing and the worker's final drain.
		// Never hold the queue lock while writing file logs.
		queueMu.Lock()
		var reason string
		switch {
		case stopped || workerCtx.Err() != nil:
			reason = "worker_stopped"
		default:
			select {
			case <-finishing:
				reason = "finishing"
			default:
				select {
				case lines <- line:
				default:
					reason = "queue_full"
				}
			}
		}
		queueMu.Unlock()
		if reason == "" {
			line.summaryRef.Log("presentation", "queued", zap.String("channel", "telegram"), zap.Time("event_at", at))
		} else {
			line.summaryRef.Log("presentation", "skipped", zap.String("channel", "telegram"), zap.String("reason", reason))
			if reason == "queue_full" {
				telemetry.dropLine() // A slow publisher must never stall a tool call.
			}
		}
	}
	queueLine := func(line progressLine) { queueAt(time.Now(), line) }
	if initialLine != "" {
		queueLine(progressLine{text: initialLine})
	}
	go func() {
		defer close(done)
		defer cancel()
		reason := "context_ended"
		defer func() {
			queueMu.Lock()
			stopped = true
			queueMu.Unlock()
			for len(lines) != 0 {
				logSkippedProgressSummary(<-lines, reason)
			}
		}()
		if previous != nil {
			select {
			case <-previous:
			case <-workerCtx.Done():
				return
			}
		}
		reason = runTurnProgress(workerCtx, b, k, lines, silentCompletion, finishing, telemetry)
	}()

	var detach func()
	if tickers := tickersIn(ctx); attachTickers && tickers != nil && tickers.key == k {
		detach = tickers.setProgress(queueLine)
	}
	reportPublicSummary := func(summary string, ref servicelog.PublicSummary) {
		at := time.Now()
		entries := turnprogress.SummaryEntries(summary)
		if len(entries) == 0 {
			ref.Log("presentation", "skipped", zap.String("channel", "telegram"), zap.String("reason", "empty_or_oversized_preview"))
			return
		}
		// Count each non-empty logical summary once, including reports beyond
		// the display cap, before deciding whether to publish its entries.
		if telemetry.receive(false) > reasoningSummaryMaxLines {
			ref.Log("presentation", "skipped", zap.String("channel", "telegram"), zap.String("reason", "summary_line_cap"), zap.Int("limit", reasoningSummaryMaxLines))
			return
		}
		// All entries share one queue slot so queue pressure drops the whole
		// summary, never a tail. The first can join the current message if it
		// won't evict an earlier summary; later entries force new messages.
		queueAt(at, progressLine{segments: entries, summary: true, summaryRef: ref})
	}
	reportToolRoundText := func(text string) {
		at := time.Now()
		if line := turnprogress.ToolRoundTextLine(text); line != "" {
			queueAt(at, progressLine{text: line})
		}
	}
	reportActivity := func(name, detail string) {
		at := time.Now()
		if line := turnprogress.ToolActivityLine(name, detail); line != "" {
			telemetry.receive(true)
			queueAt(at, progressLine{text: line, literal: true})
		}
	}
	reportCompaction := func(event conversation.CompactionProgress) {
		at := time.Now()
		if line := turnprogress.CompactionLine(event); line != "" {
			queueAt(at, progressLine{text: line, compactionComplete: event.Phase == conversation.CompactionCompleted})
		}
	}

	var once sync.Once
	finish := func() summaryDelivery {
		once.Do(func() {
			if detach != nil {
				detach()
			}
			queueMu.Lock()
			close(finishing)
			queueMu.Unlock()
		})
		timer := time.NewTimer(reasoningSummaryFinishTimeout)
		defer timer.Stop()
		select {
		case <-done:
			return telemetry.snapshot("completed")
		case <-ctx.Done():
			return telemetry.snapshot("canceled")
		case <-timer.C:
			cancel() // This optional display must not hold up the real reply.
			return telemetry.snapshot("timeout")
		}
	}
	return progressSegment{
		reportLine:          queueLine,
		reportSummary:       func(text string) { reportPublicSummary(text, servicelog.NewPublicSummary(ctx)) },
		reportPublicSummary: reportPublicSummary,
		reportToolRoundText: reportToolRoundText,
		reportActivity:      reportActivity,
		reportInvalidTool: func(name, args string) {
			telemetry.receive(true)
			queueLine(progressLine{text: turnprogress.InvalidToolCallLine(name, args), invalidTool: true})
		},
		reportCompaction: reportCompaction,
		reportSilentCompletion: func(reason string) {
			select {
			case <-workerCtx.Done():
				return
			case <-finishing:
				return
			default:
			}
			// Reserve the terminal line even when ordinary progress fills the queue.
			select {
			case silentCompletion <- progressLine{text: timestampProgressLine(turnprogress.SilentCompletionLine(reason))}:
			default:
			}
		},
		finish: finish,
	}
}

// Preserve the record's time through batching and later edits.
func timestampProgressLine(text string) string {
	return turnprogress.Timestamp(time.Now(), text)
}

func runTurnProgress(ctx context.Context, b *bot.Bot, k conversation.Key, reports, silentCompletion <-chan progressLine, finishing <-chan struct{}, telemetry *summaryTelemetry) (exitReason string) {
	exitReason = "worker_stopped"
	tickers := tickersIn(ctx)
	if tickers != nil && tickers.key != k {
		tickers = nil
	}
	message := new(progressMessage)
	var current progressMessage
	var batch []progressLine
	defer func() {
		for _, line := range batch {
			logSkippedProgressSummary(line, exitReason)
		}
	}()
	trackLatest := false
	// freshMessage forces the next publish to send a new message instead of
	// resuming the ticker display's latest one. It is set when a summary
	// explicitly opens a new segment; otherwise trackLatest would hand back the
	// message that was just published and merge the overflow into it.
	freshMessage := false
	queue := func(line progressLine) {
		batch = append(batch, line)
		trackLatest = trackLatest || line.ticker != nil
	}
	page := 0
	freshPage := func() {
		page++
		message, current = new(progressMessage), progressMessage{}
		freshMessage = true
	}
	prepare := func() (progressMessage, map[*tickerNotice]bool, int, bool) {
		next := current
		next.lines = slices.Clone(current.lines)
		next.styles = slices.Clone(current.styles)
		var notices map[*tickerNotice]bool
		changed := false
		for i, line := range batch {
			text, style := line.text, progressPlain
			switch {
			case line.ticker != nil:
				if line.resume && (line.ticker.display.Load() == message || notices[line.ticker]) {
					continue
				}
				event := line.ticker.event
				event.Name = turnprogress.SingleLine(event.Name)
				text = turnprogress.TickerEntry(line.at, event, line.resume, line.ticker.display.Load() == nil)
				style = progressLiteral
			case line.invalidTool:
				style = progressInvalidTool
			case line.literal:
				style = progressLiteral
			case line.summary:
				style = progressSummary
			}
			if next.wouldEvictSummary(text) {
				return next, notices, i, changed
			}
			if line.ticker != nil {
				if notices == nil {
					notices = make(map[*tickerNotice]bool)
				}
				notices[line.ticker] = true
			}
			next.append(text, style)
			changed = true
		}
		return next, notices, len(batch), changed
	}
	publishPage := func() bool {
		if ctx.Err() != nil {
			exitReason = "context_ended"
			return false
		}
		if len(batch) == 0 {
			return true
		}
		version, release := reserveProgressVersion(ctx, k.ChatID)
		defer release()
		if trackLatest && !freshMessage {
			latest, snapshot := tickers.display.latestProgress()
			if latest != nil {
				message, current = latest, snapshot
			} else if current.id != 0 {
				message, current = new(progressMessage), progressMessage{}
			}
		}
		version.messageID = current.id
		next, notices, consumed, changed := prepare()
		advance := func() {
			clear(batch[:consumed])
			batch = batch[consumed:]
			if len(batch) != 0 {
				freshPage()
			}
		}
		if !changed {
			advance()
			return true
		}
		snapshot := next.snapshot(version.number)
		rich := richProgress(snapshot.Text, snapshot.formatting)
		completion := slices.ContainsFunc(batch[:consumed], func(line progressLine) bool { return line.compactionComplete })
		sent := next.id == 0
		operation := "edit"
		if sent {
			operation = "send"
		}
		logDelivery := func(outcome, reason string, receipt *models.Message, details ...zap.Field) {
			fields := []zap.Field{zap.String("channel", "telegram"), zap.Int("page", page),
				zap.String("delivery_operation", operation), zap.Int64("expected_chat_id", k.ChatID), zap.Int("expected_thread_id", k.ThreadID)}
			if !sent {
				fields = append(fields, zap.Int("expected_message_id", current.id))
			}
			if receipt != nil {
				// On request failure the SDK may return a zero-value Message,
				// which is not a platform receipt. Omit unreported IDs.
				if receipt.ID != 0 {
					fields = append(fields, zap.Int("receipt_message_id", receipt.ID))
				}
				if receipt.Chat.ID != 0 {
					fields = append(fields, zap.Int64("receipt_chat_id", receipt.Chat.ID))
				}
				if receipt.MessageThreadID != 0 {
					fields = append(fields, zap.Int("receipt_thread_id", receipt.MessageThreadID))
				}
				if outcome == "acknowledged" {
					fields = append(fields, zap.Int("message_id", receipt.ID))
				}
			}
			if reason != "" {
				fields = append(fields, zap.String("reason", reason))
			}
			for _, line := range batch[:consumed] {
				line.summaryRef.Log("delivery", outcome, append(fields, details...)...)
			}
		}
		logDelivery("submitted", "", nil)
		request, observation := observeTelegramRequest(ctx, func(attempt int) {
			logDelivery("attempted", "", nil, zap.Int("delivery_attempt", attempt))
		})
		var receipt *models.Message
		var err error
		if sent {
			telemetry.submitted(&telemetry.delivery.send)
			receipt, err = queueTelegramMessage(request, k.ChatID, outboxSendProgress, reasoningSummaryRequestTimeout, progressVersion{}, func(request context.Context) (*models.Message, error) {
				defer telemetry.begin(&telemetry.delivery.send, completion)()
				m, err := sendRichProgress(request, b, k, rich)
				return m, confirmSend(k, m, err)
			})
			telemetry.finishOperation(&telemetry.delivery.send, err, "sent")
		} else {
			telemetry.submitted(&telemetry.delivery.edit)
			receipt, err = queueTelegramMessage(request, k.ChatID, outboxEditProgress, reasoningSummaryRequestTimeout, version, func(request context.Context) (*models.Message, error) {
				defer telemetry.begin(&telemetry.delivery.edit, completion)()
				m, err := editRichProgress(request, b, k, version.messageID, rich)
				if err == nil && (!acknowledgesTopic(m, k) || m.ID != version.messageID) {
					err = errTelegramUnconfirmed
				}
				return m, err
			})
			telemetry.finishOperation(&telemetry.delivery.edit, err, "edited")
		}
		if err != nil {
			outcome := "unconfirmed"
			if observation.count() == 0 {
				outcome = "not_attempted"
			}
			logDelivery(outcome, progressReceiptReason(k, next.id, receipt, err), receipt, zap.Int("delivery_attempt_count", observation.count()))
			advance() // Only the remaining, unattempted summaries should be skipped.
			exitReason = "page_delivery_failed"
			return false
		}
		next.id = receipt.ID
		logDelivery("acknowledged", "", receipt, zap.Int("delivery_attempt_count", observation.count()))
		if tickers != nil {
			tickers.display.published(message, next, sent, version.number)
			for notice := range notices {
				notice.display.Store(message)
			}
		}
		snapshot.MessageID = next.id
		noteShutdownProgress(ctx, snapshot)
		current = next
		freshMessage = false
		advance()
		return true
	}
	publish := func() bool {
		for len(batch) != 0 {
			if !publishPage() {
				return false
			}
		}
		return true
	}
	// ingest applies the same segment boundary for both live receives and the
	// finishing/refresh bulk drain: an overflow summary entry first publishes the
	// message already being edited, then starts a fresh physical message so the
	// earlier segment cannot be trimmed away by AppendVisible's budget, and so
	// the ticker display cannot hand that message back for an edit.
	ingest := func(line progressLine) bool {
		if len(line.segments) == 0 {
			queue(line)
			return true
		}
		for i, segment := range line.segments {
			if i > 0 {
				if !publish() {
					logSkippedProgressSummary(line, exitReason)
					return false
				}
				freshPage()
			}
			queue(progressLine{text: segment, summary: true, summaryRef: line.summaryRef})
		}
		return true
	}
	drain := func() bool {
		for range turnProgressQueueLines {
			select {
			case line := <-reports:
				if !ingest(line) {
					return false
				}
			default:
				return true
			}
		}
		return true
	}

	var timer *time.Timer
	var edit <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			exitReason = "context_ended"
			return
		case <-finishing:
			if !drain() {
				return
			}
			select {
			case line := <-silentCompletion:
				queue(line)
			default:
			}
			if publish() {
				exitReason = "finishing"
			}
			return
		case <-edit:
			edit = nil
			if !drain() {
				return
			}
			if !publish() {
				return
			}
		case line := <-reports:
			if !ingest(line) {
				return
			}
			if current.id == 0 {
				if !publish() {
					return
				}
			} else if edit == nil {
				if timer == nil {
					timer = time.NewTimer(reasoningSummaryEditInterval)
				} else {
					timer.Reset(reasoningSummaryEditInterval)
				}
				edit = timer.C
			}
		}
	}
}

func logSkippedProgressSummary(line progressLine, reason string) {
	line.summaryRef.Log("delivery", "skipped", zap.String("channel", "telegram"), zap.String("reason", reason))
}

func progressReceiptReason(k conversation.Key, expectedID int, receipt *models.Message, err error) string {
	if !errors.Is(err, errTelegramUnconfirmed) {
		return telegramRequestOutcome(err, false, "")
	}
	switch {
	case receipt == nil:
		return "receipt_missing"
	case receipt.ID <= 0:
		return "invalid_message_id"
	case receipt.Chat.ID != 0 && receipt.Chat.ID != k.ChatID:
		return "receipt_chat_mismatch"
	case !acknowledgesTopic(receipt, k):
		return "receipt_thread_mismatch"
	case expectedID != 0 && receipt.ID != expectedID:
		return "receipt_message_mismatch"
	default:
		return "receipt_unconfirmed"
	}
}

// Check the exact eviction order before mutating a candidate page. Ordinary
// entries still roll off the front, but an acknowledged or pending summary
// gets its own page rather than disappearing from the chat.
func (p *progressMessage) wouldEvictSummary(line string) bool {
	if len(p.lines) == 0 {
		return false
	}
	units := p.units + 1 + utf16Units(line)
	for i := 0; units > turnProgressMaxUTF16 && i < len(p.lines); i++ {
		if p.styles[i] == progressSummary {
			return true
		}
		units -= utf16Units(p.lines[i]) + 1
	}
	return false
}

func (p *progressMessage) append(line string, style progressStyle) {
	p.lines, p.units = turnprogress.AppendVisible(p.lines, p.units, line)
	p.styles = append(p.styles, style)
	p.styles = p.styles[len(p.styles)-len(p.lines):]
}

func (p *progressMessage) snapshot(version uint64) acknowledgedProgress {
	snapshot := acknowledgedProgress{MessageID: p.id, Text: strings.Join(p.lines, "\n"), version: version}
	line := 0
	for i, entry := range p.lines {
		count := strings.Count(entry, "\n") + 1
		switch p.styles[i] {
		case progressLiteral:
			for offset := range count {
				snapshot.formatting.Literal = append(snapshot.formatting.Literal, line+offset)
			}
		case progressInvalidTool:
			snapshot.formatting.InvalidTool = append(snapshot.formatting.InvalidTool, line)
		case progressSummary:
			for offset := range count {
				snapshot.formatting.Summary = append(snapshot.formatting.Summary, line+offset)
			}
		}
		line += count
	}
	return snapshot
}

func utf16Units(text string) int {
	return turnprogress.UTF16Units(text)
}
