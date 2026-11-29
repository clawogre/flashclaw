package tools

import (
	"context"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

type activitySinkKey struct{}

// WithActivitySink attaches a synchronous callback for tool starts. The
// callback receives the registered tool name and a short display-only detail.
// A nil callback disables reports for the returned context.
func WithActivitySink(ctx context.Context, report func(name, detail string)) context.Context {
	return context.WithValue(ctx, activitySinkKey{}, report)
}

func reportActivity(ctx context.Context, name, detail string) {
	if report, _ := ctx.Value(activitySinkKey{}).(func(string, string)); report != nil && ctx.Err() == nil {
		report(name, detail)
	}
}

func invalidActivityRune(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control)
}

const maxActivityPathChars = 80

func activityPath(path string) string {
	// Treat this as display text only; in particular do not resolve dots or
	// symlinks or substitute the shortened path into the real tool arguments.
	volume := filepath.VolumeName(path)
	parts := strings.FieldsFunc(filepath.ToSlash(path[len(volume):]), func(r rune) bool { return r == '/' })
	prefix := ""
	if len(parts) > 2 || filepath.IsAbs(path) || volume != "" {
		prefix = "…/"
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	detail := prefix + strings.Join(parts, "/")
	detail = strings.Map(func(r rune) rune {
		if invalidActivityRune(r) {
			return unicode.ReplacementChar
		}
		return r
	}, detail)
	if count := utf8.RuneCountInString(detail); count > maxActivityPathChars {
		for i := range detail {
			if count < maxActivityPathChars {
				return "…" + detail[i:]
			}
			count--
		}
	}
	return detail
}
