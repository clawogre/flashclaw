package telegram

import (
	"context"
	"strings"
	"sync"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	reasoningSummaryHeader         = "思考摘要"
	reasoningSummaryMaxRunes       = 20
	reasoningSummaryMaxLines       = 24
	reasoningSummaryEditInterval   = time.Second
	reasoningSummaryRequestTimeout = 450 * time.Millisecond
	reasoningSummaryFinishTimeout  = 650 * time.Millisecond
)

// startReasoningSummary accepts only summaries explicitly intended for display.
// Its context is the topic worker's, not the model turn's: finish can flush a
// pending update after the turn ends, before the worker sends the real reply.
func startReasoningSummary(ctx context.Context, b *bot.Bot, k conversation.Key, messageID int) (report func(string), finish func() summaryDelivery) {
	workerCtx, cancel := context.WithCancel(ctx)
	lines := make(chan string, reasoningSummaryMaxLines)
	finishing := make(chan struct{})
	done := make(chan struct{})
	telemetry := newSummaryTelemetry()
	go func() {
		defer close(done)
		defer cancel()
		runReasoningSummary(workerCtx, b, k, messageID, lines, finishing, telemetry)
	}()

	var once sync.Once
	report = func(summary string) {
		line := reasoningSummaryLine(summary)
		if line == "" {
			return
		}
		telemetry.receive()
		select {
		case <-workerCtx.Done():
			return
		case <-finishing:
			return
		default:
		}
		select {
		case lines <- line:
		default: // The buffer is large enough to hold all displayable lines.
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
	return report, finish
}

func reasoningSummaryLine(text string) string {
	// Trimming the whole report skips leading blank lines and ensures any
	// remaining line break really does hide nonblank content.
	text = strings.TrimSpace(text)
	count := 0
	for i, r := range text {
		switch r {
		case '\r', '\n', '\v', '\f', '\u0085', '\u2028', '\u2029':
			return strings.TrimSpace(text[:i]) + "…"
		}
		if count == reasoningSummaryMaxRunes {
			return text[:i] + "…"
		}
		count++
	}
	return strings.Clone(text)
}

func runReasoningSummary(ctx context.Context, b *bot.Bot, k conversation.Key, originalID int, reports <-chan string, finishing <-chan struct{}, telemetry *summaryTelemetry) {
	lines := make([]string, 0, reasoningSummaryMaxLines)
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
		text := reasoningSummaryHeader + "\n" + strings.Join(lines, "\n")
		if summaryID == 0 {
			observe := telemetry.begin(&telemetry.delivery.send)
			m, err := b.SendMessage(requestCtx, &bot.SendMessageParams{
				ChatID:             k.ChatID,
				MessageThreadID:    k.ThreadID,
				Text:               text,
				ReplyParameters:    &models.ReplyParameters{MessageID: originalID},
				LinkPreviewOptions: preview,
			})
			observe(summaryRequestOutcome(err, m != nil && m.ID > 0, "sent"))
			if err != nil || m == nil || m.ID <= 0 {
				return false // A failed send may still have reached the chat. Never send twice.
			}
			summaryID = m.ID
		} else {
			observe := telemetry.begin(&telemetry.delivery.edit)
			_, err := b.EditMessageText(requestCtx, &bot.EditMessageTextParams{
				ChatID:             k.ChatID,
				MessageID:          summaryID,
				Text:               text,
				LinkPreviewOptions: preview,
			})
			observe(summaryRequestOutcome(err, true, "edited"))
			if err != nil {
				// Best effort: stop on rejection, including forbidden and rate limiting.
				return false
			}
		}
		published = len(lines)
		return true
	}
	drain := func() {
		for len(lines) < reasoningSummaryMaxLines {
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
			if !publish() || len(lines) == reasoningSummaryMaxLines {
				return
			}
		case line := <-reports:
			lines = append(lines, line)
			if len(lines) == reasoningSummaryMaxLines {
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
