package conversation

import (
	"context"
	"strings"
)

type summarySinkKey struct{}

// WithReasoningSummarySink supplies an optional, turn-local callback for
// explicitly user-facing provider summaries. It is not part of the history.
func WithReasoningSummarySink(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, summarySinkKey{}, report)
}

// HasReasoningSummarySink reports whether the caller wants summaries.
func HasReasoningSummarySink(ctx context.Context) bool {
	report, _ := ctx.Value(summarySinkKey{}).(func(string))
	return report != nil
}

// ReportReasoningSummary publishes one provider-designated summary segment.
// Providers must not pass private reasoning, tool contents, or final text.
func ReportReasoningSummary(ctx context.Context, text string) {
	if report, _ := ctx.Value(summarySinkKey{}).(func(string)); report != nil && ctx.Err() == nil {
		report(text)
	}
}

var reasoningLineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// NormalizeReasoningLines normalizes Unicode line separators for progress display.
func NormalizeReasoningLines(text string) string {
	return reasoningLineBreaks.Replace(text)
}

// ReportReasoning chooses one public entry for a completed model request.
// reasoning must come from a documented user-displayable provider field.
func ReportReasoning(ctx context.Context, summary, reasoning string) {
	if !HasReasoningSummarySink(ctx) || ctx.Err() != nil {
		return
	}
	text := strings.TrimSpace(summary)
	if text == "" {
		text, _, _ = strings.Cut(NormalizeReasoningLines(strings.TrimSpace(reasoning)), "\n")
		text = strings.TrimSpace(text)
		count := 0
		for index := range text {
			if count == 100 {
				text = text[:index]
				break
			}
			count++
		}
	}
	if text != "" {
		ReportReasoningSummary(ctx, text)
	}
}
