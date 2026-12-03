package conversation

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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

func TestHistoryInvalidTextPreservesGroupedFallback(t *testing.T) {
	estimate := historyEstimator{}
	require.EqualValues(t, messageFramingTokens+2, estimate.message("a", "b", "\xff"))
	const envelope = `{"content":""}`
	require.Equal(t, estimateWireMessage(envelope, "\xff"), estimate.wireMessage(envelope, "\xff"))
}

func TestCompactionSummaryUsesDefaultTokenizer(t *testing.T) {
	// Digits cost one token per three characters, more than the fallback.
	summary := strings.Repeat("123", compactionSummaryTokens)
	require.Less(t, estimateMessage(summaryHistoryHeading, summary), int64(compactionSummaryTokens))
	_, err := ValidateCompactionSummary(summary, nil)
	require.ErrorContains(t, err, "exceeds estimated token budget")
}
