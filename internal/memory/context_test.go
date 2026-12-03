package memory

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestReadContextPreservesCompleteCurrentFiles(t *testing.T) {
	day := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()

	want := []note{
		{"MEMORY.md", "  long-term beginning\n" + strings.Repeat("长期<>&", 3000) + "\nlong-term end\n\n"},
	}
	for _, name := range []string{"2026-12-02.md", "2026-11-w49.md", "2026-12.md"} {
		text := "\n  beginning of " + name + "\n" + strings.Repeat("period text 雪\n", 4000) +
			markerLine("first append") + "\n\nlast complete entry\n" +
			markerLine("second append") + "\n\ntrailing entry without a marker  \n"
		want = append(want, note{name, text})
	}
	for _, n := range want {
		if err := root.WriteFile(n.File, []byte(n.Text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"2026-12-01.md", "2026-11-w48.md", "2026-11.md"} {
		if err := root.WriteFile(name, []byte("older period"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	wire := readContext(t.Context(), root, root, day, zap.NewNop())
	var got []note
	if err := json.Unmarshal([]byte(wire), &got); err != nil {
		t.Fatalf("decode snapshot (%d bytes): %v", len(wire), err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d notes, want %d", len(got), len(want))
	}
	for i, n := range got {
		if n != want[i] {
			t.Errorf("note %d = %s (%d bytes), want %s (%d bytes) with exact file content", i, n.File, len(n.Text), want[i].File, len(want[i].Text))
		}
	}
}
