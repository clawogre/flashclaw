package telegram

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	reasoningSummaryMaxRunes       = 20
	reasoningSummaryMaxLines       = 24
	turnProgressMaxLines           = reasoningSummaryMaxLines + tools.MaxCallsPerTurn
	reasoningSummaryEditInterval   = time.Second
	reasoningSummaryRequestTimeout = 3 * time.Second
	reasoningSummaryFinishTimeout  = 4 * time.Second
)

// startTurnProgress coalesces public summaries and tool activities. Its context
// is the topic worker's, so finish can flush after the model turn ends.
func startTurnProgress(ctx context.Context, b *bot.Bot, k conversation.Key, messageID int) (reportSummary func(string), reportActivity func(string, string), finish func() summaryDelivery) {
	return startProgressSegment(ctx, b, k, messageID, nil, "")
}

func startProgressSegment(ctx context.Context, b *bot.Bot, k conversation.Key, messageID int, previous <-chan struct{}, initialLine string) (reportSummary func(string), reportActivity func(string, string), finish func() summaryDelivery) {
	workerCtx, cancel := context.WithCancel(ctx)
	lineLimit := turnProgressMaxLines
	if initialLine != "" {
		lineLimit++
	}
	lines := make(chan string, lineLimit)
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
		runTurnProgress(workerCtx, b, k, messageID, lines, finishing, telemetry)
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
		default: // The buffer can hold every displayable line in a turn.
		}
	}
	reportSummary = func(summary string) {
		if line := reasoningSummaryLine(summary); line != "" && telemetry.receive(false) <= reasoningSummaryMaxLines {
			queueLine("🧠 " + line)
		}
	}
	reportActivity = func(name, detail string) {
		if line := toolActivityLine(name, detail); line != "" && telemetry.receive(true) <= tools.MaxCallsPerTurn {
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
	return reportSummary, reportActivity, finish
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
		if strings.TrimSpace(rest) != "" {
			return line + "…"
		}
		return strings.Clone(line)
	}
	return ""
}

func runTurnProgress(ctx context.Context, b *bot.Bot, k conversation.Key, originalID int, reports <-chan string, finishing <-chan struct{}, telemetry *summaryTelemetry) {
	lineLimit := cap(reports)
	lines := make([]string, 0, lineLimit)
	var summaryID, published int
	disablePreview := true
	preview := &models.LinkPreviewOptions{IsDisabled: &disablePreview}
	publish := func() bool {
		if ctx.Err() != nil {
			return false
		}
		if len(lines) == published {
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
		// Telegram entity ranges use UTF-16 code units, including the emoji.
		length := 0
		for _, r := range text {
			length += utf16.RuneLen(r)
		}
		entities := []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Length: length}}
		if summaryID == 0 {
			observe := telemetry.begin(op)
			m, err := b.SendMessage(requestCtx, &bot.SendMessageParams{
				ChatID:             k.ChatID,
				MessageThreadID:    k.ThreadID,
				Text:               text,
				Entities:           entities,
				ReplyParameters:    &models.ReplyParameters{MessageID: originalID},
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
		published = len(lines)
		return true
	}
	drain := func() {
		for len(lines) < lineLimit {
			select {
			case line := <-reports:
				lines = append(lines, line)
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
			publish() // Bypass the edit window when there is a final pending update.
			return
		case <-edit:
			edit = nil
			drain()
			if !publish() || len(lines) == lineLimit {
				return
			}
		case line := <-reports:
			lines = append(lines, line)
			if len(lines) == lineLimit {
				reports = nil // Keep the pending edit, but never accumulate more lines.
			}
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
