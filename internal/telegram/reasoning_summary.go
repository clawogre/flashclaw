package telegram

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

const (
	reasoningSummaryMaxRunes       = 100
	reasoningSummaryMaxLines       = 24
	turnProgressMaxUTF16           = 4096 // Conservative text limit, also used for entity ranges.
	turnProgressQueueLines         = 256
	reasoningSummaryEditInterval   = time.Second
	reasoningSummaryRequestTimeout = 3 * time.Second
	reasoningSummaryFinishTimeout  = 4 * time.Second
)

var beijingLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	// Keep Beijing time independent of the server's local zone even if the
	// deployed environment has no IANA time zone data.
	return time.FixedZone("Asia/Shanghai", 8*60*60)
}()

type progressSegment struct {
	reportLine             func(progressLine)
	reportSummary          func(string)
	reportToolRoundText    func(string)
	reportActivity         func(string, string)
	reportSilentCompletion func(string)
	reportCompaction       func(conversation.CompactionProgress)
	finish                 func() summaryDelivery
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
	queueLine := func(line progressLine) {
		select {
		case <-workerCtx.Done():
			return
		case <-finishing:
			return
		default:
		}
		line.text = timestampProgressLine(line.text)
		select {
		case lines <- line:
		default:
			telemetry.dropLine() // A slow publisher must never stall a tool call.
		}
	}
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
		if line := reasoningSummaryLine(summary); line != "" && telemetry.receive(false) <= reasoningSummaryMaxLines {
			queueLine(progressLine{text: "🧠 " + line})
		}
	}
	reportToolRoundText := func(text string) {
		if line := toolRoundTextLine(text); line != "" {
			queueLine(progressLine{text: line})
		}
	}
	reportActivity := func(name, detail string) {
		if line := toolActivityLine(name, detail); line != "" {
			telemetry.receive(true)
			queueLine(progressLine{text: line})
		}
	}
	reportCompaction := func(event conversation.CompactionProgress) {
		if line := compactionProgressLine(event); line != "" {
			queueLine(progressLine{text: line, compactionComplete: event.Phase == conversation.CompactionCompleted})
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
			case silentCompletion <- progressLine{text: timestampProgressLine(silentCompletionLine(reason))}:
			default:
			}
		},
		finish: finish,
	}
}

// Preserve the record's time through batching and later edits.
func timestampProgressLine(text string) string {
	return time.Now().In(beijingLocation).Format("15:04") + " " + text
}

// Provider summaries sometimes begin with Markdown, even though the progress
// message is plain text. Strip common decoration before taking the visible line.
var (
	summaryLineBreaks  = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")
	summaryLinks       = regexp.MustCompile(`!?\[([^]\[]+)\]\([^)]*\)`)
	summaryEmphasis    = regexp.MustCompile(`\*([^*]+)\*`)
	summaryDecorations = strings.NewReplacer("**", "", "__", "", "~~", "", "\x60", "")
)

func reasoningSummaryLine(text string) string {
	text = summaryLineBreaks.Replace(strings.TrimSpace(text))
	for text != "" {
		raw, rest, _ := strings.Cut(text, "\n")
		text = rest
		line := strings.TrimSpace(raw)
		if mark, rest, ok := strings.Cut(line, " "); ok && (mark == ">" || mark == "-" || mark == "*" || (mark != "" && strings.Trim(mark, "#") == "")) {
			line = rest
		}
		line = summaryLinks.ReplaceAllString(line, "$1")
		line = summaryDecorations.Replace(line)
		line = strings.TrimSpace(summaryEmphasis.ReplaceAllString(line, "$1"))
		if line == "" {
			continue
		}
		count := 0
		for i := range line {
			if count == reasoningSummaryMaxRunes {
				return strings.TrimSpace(line[:i]) + "…"
			}
			count++
		}
		return strings.Clone(line)
	}
	return ""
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
	// Snapshot again after pacing. A later visible message may arrive while
	// this publisher waits for its Telegram send slot.
	prepare := func() (progressMessage, map[*tickerNotice]bool, bool) {
		if trackLatest {
			latest, snapshot := tickers.display.latestProgress()
			if latest != nil {
				message, current = latest, snapshot
			} else if current.id != 0 {
				message, current = new(progressMessage), progressMessage{}
			}
		}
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
		next, notices, changed := prepare()
		if !changed {
			clear(batch)
			batch = batch[:0]
			return true
		}
		requestCtx, cancel := context.WithTimeout(ctx, reasoningSummaryRequestTimeout)
		defer cancel()
		op := &telemetry.delivery.edit
		if current.id == 0 {
			op = &telemetry.delivery.send
		}
		if err := paceTelegramMessage(requestCtx, true); err != nil {
			telemetry.skip(op, telegramRequestOutcome(err, false, ""))
			return false
		}
		if trackLatest {
			next, notices, changed = prepare()
			if !changed {
				clear(batch)
				batch = batch[:0]
				return true
			}
		}
		text := strings.Join(next.lines, "\n")
		entities := []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Length: next.units}}
		completion := slices.ContainsFunc(batch, func(line progressLine) bool { return line.compactionComplete })
		sent := next.id == 0
		if sent {
			observe := telemetry.begin(&telemetry.delivery.send, completion)
			m, err := b.SendMessage(requestCtx, &bot.SendMessageParams{
				ChatID:             k.ChatID,
				MessageThreadID:    k.ThreadID,
				Text:               text,
				Entities:           entities,
				LinkPreviewOptions: preview,
			})
			noteTelegramThrottle(ctx, err)
			confirmed := acknowledgesTopic(m, k)
			observe(telegramRequestOutcome(err, confirmed, "sent"))
			if err != nil || !confirmed {
				return false // A failed send may still have reached the chat. Never send twice.
			}
			next.id = m.ID
		} else {
			observe := telemetry.begin(&telemetry.delivery.edit, completion)
			_, err := b.EditMessageText(requestCtx, &bot.EditMessageTextParams{
				ChatID:             k.ChatID,
				MessageID:          next.id,
				Text:               text,
				Entities:           entities,
				LinkPreviewOptions: preview,
			})
			noteTelegramThrottle(ctx, err)
			observe(telegramRequestOutcome(err, true, "edited"))
			if err != nil {
				// Best effort: stop on rejection, including forbidden and rate limiting.
				return false
			}
		}
		if tickers != nil {
			tickers.display.published(message, next.id, next.lines, next.units, sent)
			for notice := range notices {
				notice.display.Store(message)
			}
		}
		noteShutdownProgress(ctx, next.id, text)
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
	p.units += utf16Units(line)
	if len(p.lines) != 0 {
		p.units++
	}
	p.lines = append(p.lines, line)
	// Keep complete recent lines when the message reaches Telegram's limit.
	for p.units > turnProgressMaxUTF16 && len(p.lines) > 1 {
		p.units -= utf16Units(p.lines[0]) + 1
		p.lines[0] = ""
		p.lines = p.lines[1:]
	}
}

func utf16Units(text string) int {
	units := 0
	for _, r := range text {
		units += utf16.RuneLen(r)
	}
	return units
}
