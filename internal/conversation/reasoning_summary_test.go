package conversation

import (
	"context"
	"reflect"
	"testing"
)

func TestReasoningSummarySinkIsTurnLocal(t *testing.T) {
	base := t.Context()
	var first, second []string
	one, cancel := context.WithCancel(WithReasoningSummarySink(base, func(s string) {
		first = append(first, s)
	}))
	defer cancel()
	two := WithReasoningSummarySink(base, func(s string) { second = append(second, s) })
	noSink := WithReasoningSummarySink(one, nil)
	if HasReasoningSummarySink(base) || !HasReasoningSummarySink(one) || !HasReasoningSummarySink(two) || HasReasoningSummarySink(noSink) {
		t.Fatal("unexpected summary sink availability")
	}
	ReportReasoningSummary(base, "ignored")
	ReportReasoningSummary(one, "one")
	ReportReasoningSummary(two, "two")
	ReportReasoningSummary(noSink, "muted")
	cancel()
	ReportReasoningSummary(one, "expired")
	if !reflect.DeepEqual(first, []string{"one"}) || !reflect.DeepEqual(second, []string{"two"}) {
		t.Fatalf("first sink %q, second sink %q", first, second)
	}
}
