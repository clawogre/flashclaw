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
	turnProgressMaxUTF16           = turnprogress.MaxUTF16 // Conservative text limit, also used for entity ranges.
	turnProgressQueueLines         = 256
	reasoningSummaryEditInterval   = time.Second
	reasoningSummaryRequestTimeout = 3 * time.Second
	reasoningSummaryFinishTimeout  = 4 * time.Second
)

var beijingLocation = turnprogress.BeijingLocation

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
		line.text = turnprogress.Timestamp(at, line.text)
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
		if line := turnprogress.SummaryEntry(summary); line != "" && telemetry.receive(false) <= reasoningSummaryMaxLines {
			queueAt(at, progressLine{text: line})
		}
	}
	reportToolRoundText := func(text string) {
		at := time.Now()
		if line := toolRoundTextLine(text); line != "" {
			queueAt(at, progressLine{text: line})
		}
	}
	reportActivity := func(name, detail string) {
		at := time.Now()
		if line := toolActivityLine(name, detail); line != "" {
			telemetry.receive(true)
			queueAt(at, progressLine{text: line})
		}
	}
	reportCompaction := func(event conversation.CompactionProgress) {
		at := time.Now()
		if line := compactionProgressLine(event); line != "" {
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

func reasoningSummaryLine(text string) string {
	return turnprogress.SummaryLine(text)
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
	queue := func(line progressLine) {
		batch = append(batch, line)
		trackLatest = trackLatest || line.ticker != nil
	}
	prepare := func() (progressMessage, map[*tickerNotice]bool, bool) {
		next := progressMessage{id: current.id, lines: slices.Clone(current.lines), units: current.units}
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
			// Keep the pair together through batching, trimming and recovery.
			if line.ticker != nil && line.ticker.event.Last && line.ticker.display.Load() == nil {
				stamp, _, _ := strings.Cut(text, " ")
				text += "\n" + stamp + " " + tickerStopLine(line.ticker.event.Name)
			}
			next.append(text)
			changed = true
		}
		return next, notices, changed
	}
	disablePreview := true
	preview := &models.LinkPreviewOptions{IsDisabled: &disablePreview}
	publish := func() bool {
		if ctx.Err() != nil {
			return false
		}
		if len(batch) == 0 {
			return true
		}
		version, release := reserveProgressVersion(ctx, k.ChatID)
		defer release()
		if trackLatest {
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
		text := strings.Join(next.lines, "\n")
		entities := []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Length: next.units}}
		completion := slices.ContainsFunc(batch, func(line progressLine) bool { return line.compactionComplete })
		sent := next.id == 0
		if sent {
			telemetry.submitted(&telemetry.delivery.send)
			m, err := queueTelegramMessage(ctx, k.ChatID, outboxSendProgress, reasoningSummaryRequestTimeout, progressVersion{}, func(request context.Context) (*models.Message, error) {
				defer telemetry.begin(&telemetry.delivery.send, completion)()
				m, err := b.SendMessage(request, &bot.SendMessageParams{
					ChatID: k.ChatID, MessageThreadID: k.ThreadID, Text: text,
					Entities: entities, LinkPreviewOptions: preview,
				})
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
				m, err := b.EditMessageText(request, &bot.EditMessageTextParams{
					ChatID: k.ChatID, MessageID: version.messageID, Text: text,
					Entities: entities, LinkPreviewOptions: preview,
				})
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
			tickers.display.published(message, next.id, next.lines, next.units, sent, version.number)
			for notice := range notices {
				notice.display.Store(message)
			}
		}
		noteShutdownProgress(ctx, next.id, text, version.number)
		current = next
		clear(batch)
		batch = batch[:0]
		return true
	}
	drain := func() {
		for range turnProgressQueueLines {
			select {
			case line := <-reports:
				queue(line)
			default:
				return
			}
		}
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
			drain()
			select {
			case line := <-silentCompletion:
				queue(line)
			default:
			}
			publish()
			return
		case <-edit:
			edit = nil
			drain()
			if !publish() {
				return
			}
		case line := <-reports:
			queue(line)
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

func (p *progressMessage) append(line string) {
	p.lines, p.units = turnprogress.AppendVisible(p.lines, p.units, line)
}

func utf16Units(text string) int {
	return turnprogress.UTF16Units(text)
}
