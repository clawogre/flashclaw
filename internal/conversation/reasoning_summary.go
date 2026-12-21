package conversation

import (
	"context"
	"strings"
	"unicode"

	"flashclaw/internal/servicelog"
)

type summarySinkKey struct{}

// WithReasoningSummarySink supplies an optional, turn-local callback for
// explicitly user-facing provider summaries. It is not part of the history.
func WithReasoningSummarySink(ctx context.Context, report func(string)) context.Context {
	if report == nil {
		return WithPublicSummarySink(ctx, nil)
	}
	return WithPublicSummarySink(ctx, func(text string, _ servicelog.PublicSummary) { report(text) })
}

// WithPublicSummarySink preserves the segment's diagnostic ID across layers.
func WithPublicSummarySink(ctx context.Context, report func(string, servicelog.PublicSummary)) context.Context {
	return context.WithValue(ctx, summarySinkKey{}, report)
}

// HasReasoningSummarySink reports whether the caller wants summaries.
func HasReasoningSummarySink(ctx context.Context) bool {
	report, _ := ctx.Value(summarySinkKey{}).(func(string, servicelog.PublicSummary))
	return report != nil
}

// ReportReasoningSummary publishes one provider-designated summary segment.
// Providers must not pass private reasoning, tool contents, or final text.
func ReportReasoningSummary(ctx context.Context, text string) {
	if HasReasoningSummarySink(ctx) && ctx.Err() == nil {
		ref := servicelog.NewPublicSummary(ctx)
		ref.Log("provider", "accepted")
		ReportPublicSummary(ctx, text, ref)
	}
}

func ReportPublicSummary(ctx context.Context, text string, ref servicelog.PublicSummary) {
	if report, _ := ctx.Value(summarySinkKey{}).(func(string, servicelog.PublicSummary)); report != nil && ctx.Err() == nil {
		report(text, ref)
	} else {
		ref.Log("presentation", "sink_unavailable")
	}
}

var reasoningLineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// NormalizeReasoningLines normalizes Unicode line separators for progress display.
func NormalizeReasoningLines(text string) string {
	return reasoningLineBreaks.Replace(text)
}

// ReasoningLine retains at most the first 100 code points of the first
// non-blank line of API-provided display text, including across stream deltas.
// It never accumulates subsequent lines or an entire reasoning stream.
type ReasoningLine struct {
	buf   strings.Builder
	count int
	done  bool
}

func (l *ReasoningLine) Append(chunk string) {
	if l.done {
		return
	}
	for _, r := range chunk {
		if l.count == 0 && unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '\r', '\n', '\v', '\f', '\u0085', '\u2028', '\u2029':
			l.done = true
			return
		}
		l.buf.WriteRune(r)
		l.count++
		if l.count == 100 {
			l.done = true
			return
		}
	}
}
func (l *ReasoningLine) String() string { return strings.TrimSpace(l.buf.String()) }

// ReasoningExcerpt selects a bounded fallback for a completed field.
func ReasoningExcerpt(text string) string {
	var line ReasoningLine
	line.Append(text)
	return line.String()
}

// ReportReasoning chooses one public entry for a completed model request.
// reasoning must come from a documented user-displayable provider field.
func ReportReasoning(ctx context.Context, summary, reasoning string) {
	if !HasReasoningSummarySink(ctx) || ctx.Err() != nil {
		return
	}
	text := summary
	if strings.TrimSpace(text) == "" {
		text = ReasoningExcerpt(reasoning)
	}
	if text != "" {
		ReportReasoningSummary(ctx, text)
	}
}
