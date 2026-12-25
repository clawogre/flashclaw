package conversation

import (
	"context"
	"reflect"
	"slices"
	"strings"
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

func TestReportReasoningChoosesOncePerRequest(t *testing.T) {
	long := strings.Repeat("雪", 99) + "🙂"
	summary := "    " + long + "全文\n\n第二行\n"
	var got []string
	ctx := WithReasoningSummarySink(t.Context(), func(text string) { got = append(got, text) })

	ReportReasoning(ctx, summary, "ignored fallback")
	ReportReasoning(ctx, " \r\n\t", "\n \u2028"+long+"多\n忽略")
	ReportReasoning(ctx, "\n ", "\t\u2029 ")
	ReportReasoning(ctx, "", "\r\n下一次请求\n后续内容")

	want := []string{summary, long + "…", "下一次请求"}
	if !slices.Equal(got, want) {
		t.Fatalf("entries = %q, want %q", got, want)
	}
}
