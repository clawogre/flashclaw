package model

import (
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestImageRequestBudgetBoundaries(t *testing.T) {
	for _, budget := range []ImageRequestBudget{{}, {MaxBytes: 1234}} {
		want := budget.MaxBytes
		if want == 0 {
			want = 64 << 20
		}
		require.NoError(t, budget.CheckChat(want, false))
		require.ErrorIs(t, budget.CheckChat(want+1, false), ErrChatRequestTooLarge)
		var overflow *LocalImageRequestOverflow
		if budget.Limit() != want || budget.CheckChat(want, true) != nil || !errors.As(budget.CheckChat(want+1, true), &overflow) {
			t.Fatalf("wrong boundary at %d bytes", want)
		}
	}
}

func TestFitWireToolResults(t *testing.T) {
	for _, tc := range []struct {
		deltas []int
		want   []int
	}{
		{[]int{8, -44}, []int{0, 1}},
		{[]int{-44, 8}, []int{0, 1}},
		{[]int{8, 8, -8}, []int{0, 2}},
	} {
		var results []WireToolResult
		for i, delta := range tc.deltas {
			results = append(results, WireToolResult{Position: i, Extra: delta})
		}
		var applied []int
		apply := func(result WireToolResult) { applied = append(applied, result.Position) }
		larger, saved := ApplyShortWireToolResults(results, apply)
		FitWireToolResults(saved, larger, apply)
		require.ElementsMatch(t, tc.want, applied)
	}
}

func TestWarnOutboundImageRequest(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	budget := ImageRequestBudget{Logger: zap.New(core)}
	budget.WarnOutbound("model.complete", 16<<20, 1)
	budget.WarnOutbound("model.complete", 16<<20+1, 0)
	require.Equal(t, 0, logs.Len(), "warning at threshold or for text-only request")
	budget.WarnOutbound("model.complete", 16<<20+1, 2)
	entries := logs.All()
	want := map[string]any{"operation": "model.complete", "serialized_bytes": int64(16<<20 + 1), "image_count": int64(2)}
	if len(entries) != 1 || !reflect.DeepEqual(entries[0].ContextMap(), want) {
		t.Fatalf("unexpected image request warnings: %+v", entries)
	}
}
