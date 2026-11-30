package telegram

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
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

// startTurnProgress coalesces public summaries, tool activity and compaction
// progress. Its context outlives inference so finish can flush the display.
func startTurnProgress(ctx context.Context, b *bot.Bot, k conversation.Key) (func(string), func(string, string), func(conversation.CompactionProgress), func() summaryDelivery) {
	return startProgressSegment(ctx, b, k, nil, "")
}

func startProgressSegment(ctx context.Context, b *bot.Bot, k conversation.Key, previous <-chan struct{}, initialLine string) (reportSummary func(string), reportActivity func(string, string), reportCompaction func(conversation.CompactionProgress), finish func() summaryDelivery) {
	workerCtx, cancel := context.WithCancel(ctx)
	lines := make(chan string, turnProgressQueueLines)
	if initialLine != "" {
		lines <- initialLine
	}
	finishing := make(chan struct{})
	done := make(chan struct{})
	telemetry := newSummaryTelemetry()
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
		runTurnProgress(workerCtx, b, k, lines, finishing, telemetry)
	}()

	var once sync.Once
	queueLine := func(line string) {
		select {
		case <-workerCtx.Done():
			return
		case <-finishing:
			return
		default:
		}
		select {
		case lines <- line:
		default:
			telemetry.dropLine() // A slow publisher must never stall a tool call.
		}
	}
	reportSummary = func(summary string) {
		if line := reasoningSummaryLine(summary); line != "" && telemetry.receive(false) <= reasoningSummaryMaxLines {
			queueLine("🧠 " + line)
		}
	}
	reportActivity = func(name, detail string) {
		if line := toolActivityLine(name, detail); line != "" {
			telemetry.receive(true)
			queueLine(line)
		}
	}
	reportCompaction = func(event conversation.CompactionProgress) {
		if line := compactionProgressLine(event); line != "" {
			queueLine(line)
		}
	}
	finish = func() summaryDelivery {
		once.Do(func() { close(finishing) })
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
	return reportSummary, reportActivity, reportCompaction, finish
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

func runTurnProgress(ctx context.Context, b *bot.Bot, k conversation.Key, reports <-chan string, finishing <-chan struct{}, telemetry *summaryTelemetry) {
	var lines []string
	var summaryID, textUnits int
	dirty := false
	utf16Units := func(line string) int {
		units := 0
		for _, r := range line {
			units += utf16.RuneLen(r)
		}
		return units
	}
	appendLine := func(line string) {
		textUnits += utf16Units(line)
		if len(lines) != 0 {
			textUnits++ // Newline separator.
		}
		lines = append(lines, line)
		// Individual progress labels are already bounded. Preserve complete
		// recent lines and keep the same message when older lines overflow.
		for textUnits > turnProgressMaxUTF16 && len(lines) > 1 {
			textUnits -= utf16Units(lines[0]) + 1
			lines[0] = ""
			lines = lines[1:]
		}
		dirty = true
	}
	disablePreview := true
	preview := &models.LinkPreviewOptions{IsDisabled: &disablePreview}
	publish := func() bool {
		if ctx.Err() != nil {
			return false
		}
		if !dirty {
			return true
		}
		requestCtx, cancel := context.WithTimeout(ctx, reasoningSummaryRequestTimeout)
		defer cancel()
		op := &telemetry.delivery.edit
		if summaryID == 0 {
			op = &telemetry.delivery.send
		}
		if err := paceTelegramMessage(requestCtx, true); err != nil {
			telemetry.skip(op, telegramRequestOutcome(err, false, ""))
			return false
		}
		text := strings.Join(lines, "\n")
		entities := []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Length: textUnits}}
		if summaryID == 0 {
			observe := telemetry.begin(op)
			m, err := b.SendMessage(requestCtx, &bot.SendMessageParams{
				ChatID:             k.ChatID,
				MessageThreadID:    k.ThreadID,
				Text:               text,
				Entities:           entities,
				LinkPreviewOptions: preview,
			})
			noteTelegramThrottle(ctx, err)
			observe(telegramRequestOutcome(err, m != nil && m.ID > 0, "sent"))
			if err != nil || m == nil || m.ID <= 0 {
				return false // A failed send may still have reached the chat. Never send twice.
			}
			summaryID = m.ID
		} else {
			observe := telemetry.begin(op)
			_, err := b.EditMessageText(requestCtx, &bot.EditMessageTextParams{
				ChatID:             k.ChatID,
				MessageID:          summaryID,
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
		dirty = false
		return true
	}
	flush := func() bool {
		for i := 0; i < turnProgressQueueLines; i++ {
			select {
			case line := <-reports:
				appendLine(line)
			default:
				return publish()
			}
		}
		return publish()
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
			flush()
			return
		case <-edit:
			edit = nil
			if !flush() {
				return
			}
		case line := <-reports:
			appendLine(line)
			if summaryID == 0 {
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
