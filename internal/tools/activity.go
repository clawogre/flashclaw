package tools

import (
	"context"
	"strings"
	"unicode"
)

type activitySinkKey struct{}

// WithActivitySink attaches a synchronous callback for tool activity. The
// callback receives the registered tool name and a short display-only detail.
// A nil callback disables reports for the returned context.
func WithActivitySink(ctx context.Context, report func(name, detail string)) context.Context {
	return context.WithValue(ctx, activitySinkKey{}, report)
}

func reportActivity(ctx context.Context, name, detail string) {
	if ctx.Err() == nil {
		reportCommittedActivity(ctx, name, detail)
	}
}

func reportCommittedActivity(ctx context.Context, name, detail string) {
	if report, _ := ctx.Value(activitySinkKey{}).(func(string, string)); report != nil {
		report(name, detail)
	}
}

func invalidActivityRune(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control)
}

func activityPreview(text string) string {
	const maxFullRunes = 100
	detail := text
	if runes := []rune(text); len(runes) > maxFullRunes {
		const keptRunes = maxFullRunes / 2
		detail = string(runes[:keptRunes]) + "…" + string(runes[len(runes)-keptRunes:])
	}
	return strings.Map(func(r rune) rune {
		if invalidActivityRune(r) {
			return unicode.ReplacementChar
		}
		return r
	}, detail)
}
