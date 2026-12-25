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

// ReasoningPreviewRunes is the maximum number of original code points shown.
const ReasoningPreviewRunes = 100

// ReasoningLine captures a bounded first non-blank line across transport
// events. On overflow it keeps an ellipsis as a signal for the shared preview
// formatter, without forwarding any original text past the limit.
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
		if l.count == ReasoningPreviewRunes {
			l.buf.WriteRune('…')
			l.done = true
			return
		}
		l.buf.WriteRune(r)
		l.count++
	}
}
func (l *ReasoningLine) String() string { return strings.TrimSpace(l.buf.String()) }

// ReportReasoning chooses one public entry for a completed model request.
// reasoning must come from a documented user-displayable provider field.
func ReportReasoning(ctx context.Context, summary, reasoning string) {
	if !HasReasoningSummarySink(ctx) || ctx.Err() != nil {
		return
	}
	text := summary
	if strings.TrimSpace(text) == "" {
		var line ReasoningLine
		line.Append(reasoning)
		text = line.String()
	}
	if text != "" {
		ReportReasoningSummary(ctx, text)
	}
}
