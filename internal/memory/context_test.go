package memory

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestReadContextKeepsOlderFittingAddenda(t *testing.T) {
	day := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const daily = "2026-12-02.md"
	const weekly = "2026-11-w49.md"
	const monthly = "2026-12.md"
	longTerm := strings.Repeat("l", 8000)
	oldDaily := strings.Repeat("o", 6000)
	newDaily := strings.Repeat("n", 5000)
	week := strings.Repeat("w", 4000)
	const oldMonth = "monthly clarification"
	for _, tc := range []struct{ name, oversized string }{
		{"plain text", strings.Repeat("x", 18000)},
		{"JSON escaped text", strings.Repeat("<", 4000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if err := root.WriteFile("MEMORY.md", []byte(longTerm), 0600); err != nil {
				t.Fatal(err)
			}
			for _, block := range []struct{ file, marker, text string }{
				{daily, "epoch 1 1", oldDaily},
				{daily, "epoch 2 1", newDaily},
				{daily, "epoch 3 1", tc.oversized},
				{weekly, "test week", week},
				{monthly, "old month", oldMonth},
				{monthly, "new month", strings.Repeat("m", 3000)},
			} {
				if err := appendBlock(root, block.file, block.marker, block.text); err != nil {
					t.Fatal(err)
				}
			}
			wire := readContext(t.Context(), root, root, day, zap.NewNop())
			var got []note
			if err := json.Unmarshal([]byte(wire), &got); err != nil || len(wire) > 24<<10 {
				t.Fatalf("invalid snapshot: %d bytes, decode error %v", len(wire), err)
			}
			want := []note{{"MEMORY.md", longTerm}, {daily, newDaily}, {daily, oldDaily}, {weekly, week}, {monthly, oldMonth}}
			if len(got) != len(want) {
				t.Fatalf("got %d notes, want %d", len(got), len(want))
			}
			for i, n := range got {
				if n != want[i] {
					t.Errorf("note %d = %s (%d bytes), want %s (%d bytes) with complete matching text", i, n.File, len(n.Text), want[i].File, len(want[i].Text))
				}
			}
		})
	}
}
