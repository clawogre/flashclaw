package conversation

import "context"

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
