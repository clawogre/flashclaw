package conversation

import (
	"strings"
	"testing"
	"unicode/utf8"

	"git.wolfogre.com/clawogre/flashclaw/internal/texttokens"
)

func TestHistoryToolTextCountIncludesEscapedJSON(t *testing.T) {
	const envelope = `{"role":"tool","tool_call_id":"","content":""}`
	fields := []string{`call"\001`, "<>&\n雪🌍\u2028"}
	const want = `{"role":"tool","tool_call_id":"call\"\\001","content":"\u003c\u003e\u0026\n雪🌍\u2028"}`
	estimate := historyEstimator{count: func(text string) (int64, bool) {
		if text != want {
			t.Fatalf("tool count received %q, want %q", text, want)
		}
		return 37, true
	}}
	if got := estimate.wireMessage(envelope, fields...); got != 37+messageFramingTokens {
		t.Fatalf("tool estimate = %d", got)
	}
	estimate.count = func(string) (int64, bool) { return 0, false }
	if got, want := estimate.wireMessage(envelope, fields...), estimateWireMessage(envelope, fields...); got != want {
		t.Fatalf("fallback tool estimate = %d, want %d", got, want)
	}
}

func TestHistoryTextGuardPreservesFallback(t *testing.T) {
	estimate := historyEstimator{count: func(text string) (int64, bool) {
		t.Fatalf("unexpected count of %d bytes (valid UTF-8 = %t)", len(text), utf8.ValidString(text))
		return 0, false
	}}
	for _, text := range []string{"\xff", strings.Repeat("a", texttokens.MaxBytes)} {
		if got, want := estimate.message(summaryHistoryHeading, text), estimateMessage(summaryHistoryHeading, text); got != want {
			t.Fatalf("message estimate = %d, want %d", got, want)
		}
		const envelope = `{"content":""}`
		if got, want := estimate.wireMessage(envelope, text), estimateWireMessage(envelope, text); got != want {
			t.Fatalf("tool estimate = %d, want %d", got, want)
		}
	}
}
