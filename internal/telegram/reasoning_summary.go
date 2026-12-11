package telegram

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"flashclaw/internal/conversation"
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
	reportToolRoundText    func(string)
	reportActivity         func(string, string)
	reportSilentCompletion func(string)
	reportCompaction       func(conversation.CompactionProgress)
	finish                 func() summaryDelivery
}

func (p *progressSegment) observe(ctx context.Context) context.Context {
	// Follow-ups replace the active segment while the model keeps this context.
	// Resolve model and tool reports at delivery, keeping compaction on the initial segment.
	return turnprogress.Observe(ctx,
		func(text string) { p.reportSummary(text) },
		func(text string) { p.reportToolRoundText(text) },
		func(name, detail string) { p.reportActivity(name, detail) },
		p.reportCompaction,
	)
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
	queueAt := func(at time.Time, line progressLine) {
		select {
		case <-workerCtx.Done():
			return
		case <-finishing:
			return
		default:
		}
		if line.ticker == nil {
			if !line.multiline {
				line.text = turnprogress.SingleLine(line.text)
			}
			line.text = turnprogress.Timestamp(at, line.text)
			for i, segment := range line.segments {
				line.segments[i] = turnprogress.Timestamp(at, segment)
			}
		} else {
			line.at = at
		}
		select {
		case lines <- line:
		default:
			telemetry.dropLine() // A slow publisher must never stall a tool call.
		}
	}
	queueLine := func(line progressLine) { queueAt(time.Now(), line) }
	if initialLine != "" {
		queueLine(progressLine{text: initialLine})
	}
	go func() {
		defer close(done)
		defer cancel()
		if previous != nil {
			select {
			case <-previous:
			case <-workerCtx.Done():
				return
			}
		}
		runTurnProgress(workerCtx, b, k, lines, silentCompletion, finishing, telemetry)
	}()

	var detach func()
	if tickers := tickersIn(ctx); attachTickers && tickers != nil && tickers.key == k {
		detach = tickers.setProgress(queueLine)
	}
	reportSummary := func(summary string) {
		at := time.Now()
		entries := turnprogress.SummaryEntries(summary)
		if len(entries) == 0 {
			return
		}
		// Count each non-empty logical summary once, including reports beyond
		// the display cap, before deciding whether to publish its entries.
		if telemetry.receive(false) > reasoningSummaryMaxLines {
			return
		}
		if len(entries) == 0 {
			return
		}
		// The first entry, including its internal line breaks, is coalesced into
		// the message already being edited. Only an overflow entry from a summary
		// longer than one message opens a new physical message. All entries share
		// one queue slot so queue pressure drops the whole summary, never a tail.
		queueAt(at, progressLine{segments: entries, multiline: true})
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
			close(finishing)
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
		reportSummary:       reportSummary,
		reportToolRoundText: reportToolRoundText,
		reportActivity:      reportActivity,
		reportCompaction:    reportCompaction,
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

func runTurnProgress(ctx context.Context, b *bot.Bot, k conversation.Key, reports, silentCompletion <-chan progressLine, finishing <-chan struct{}, telemetry *summaryTelemetry) {
	tickers := tickersIn(ctx)
	if tickers != nil && tickers.key != k {
		tickers = nil
	}
	message := new(progressMessage)
	var current progressMessage
	var batch []progressLine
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
	prepare := func() (progressMessage, map[*tickerNotice]bool, bool) {
		next := current
		next.lines = slices.Clone(current.lines)
		next.literal = slices.Clone(current.literal)
		var notices map[*tickerNotice]bool
		changed := false
		for _, line := range batch {
			if line.ticker != nil {
				if line.resume && (line.ticker.display.Load() == message || notices[line.ticker]) {
					continue
				}
				if notices == nil {
					notices = make(map[*tickerNotice]bool)
				}
				notices[line.ticker] = true
			}
			text := line.text
			if line.ticker != nil {
				event := line.ticker.event
				event.Name = turnprogress.SingleLine(event.Name)
				text = turnprogress.TickerEntry(line.at, event, line.resume, line.ticker.display.Load() == nil)
			}
			next.append(text, line.literal || line.ticker != nil)
			changed = true
		}
		return next, notices, changed
	}
	publish := func() bool {
		if ctx.Err() != nil {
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
		next, notices, changed := prepare()
		if !changed {
			clear(batch)
			batch = batch[:0]
			return true
		}
		snapshot := next.snapshot(version.number)
		rich := richProgress(snapshot.Text, snapshot.literalLines...)
		completion := slices.ContainsFunc(batch, func(line progressLine) bool { return line.compactionComplete })
		sent := next.id == 0
		if sent {
			telemetry.submitted(&telemetry.delivery.send)
			m, err := queueTelegramMessage(ctx, k.ChatID, outboxSendProgress, reasoningSummaryRequestTimeout, progressVersion{}, func(request context.Context) (*models.Message, error) {
				defer telemetry.begin(&telemetry.delivery.send, completion)()
				m, err := sendRichProgress(request, b, k, rich)
				return m, confirmSend(k, m, err)
			})
			telemetry.finishOperation(&telemetry.delivery.send, err, "sent")
			if err != nil {
				return false
			}
			next.id = m.ID
		} else {
			telemetry.submitted(&telemetry.delivery.edit)
			_, err := queueTelegramMessage(ctx, k.ChatID, outboxEditProgress, reasoningSummaryRequestTimeout, version, func(request context.Context) (*models.Message, error) {
				defer telemetry.begin(&telemetry.delivery.edit, completion)()
				m, err := editRichProgress(request, b, k, version.messageID, rich)
				if err == nil && (!acknowledgesTopic(m, k) || m.ID != version.messageID) {
					err = errTelegramUnconfirmed
				}
				return m, err
			})
			telemetry.finishOperation(&telemetry.delivery.edit, err, "edited")
			if err != nil {
				return false
			}
		}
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
		clear(batch)
		batch = batch[:0]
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
					return false
				}
				message, current = new(progressMessage), progressMessage{}
				freshMessage = true
			}
			queue(progressLine{text: segment, multiline: true})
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
			publish()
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

func (p *progressMessage) append(line string, literal bool) {
	p.lines, p.units = turnprogress.AppendVisible(p.lines, p.units, line)
	p.literal = append(p.literal, literal)
	p.literal = p.literal[len(p.literal)-len(p.lines):]
}

func (p *progressMessage) snapshot(version uint64) acknowledgedProgress {
	snapshot := acknowledgedProgress{MessageID: p.id, Text: strings.Join(p.lines, "\n"), version: version}
	line := 0
	for i, entry := range p.lines {
		count := strings.Count(entry, "\n") + 1
		if p.literal[i] {
			for offset := range count {
				snapshot.literalLines = append(snapshot.literalLines, line+offset)
			}
		}
		line += count
	}
	return snapshot
}

func utf16Units(text string) int {
	return turnprogress.UTF16Units(text)
}
