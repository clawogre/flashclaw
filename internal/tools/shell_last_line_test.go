package tools

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShellLastLineBoundaries(t *testing.T) {
	const wide = "🙂"
	type step struct{ chunk, want string }
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"empty and CRLF", []step{{"", ""}, {"\r\n", ""}, {"ready\r", "ready"}, {"\n\n", "ready"}, {"  next  \n", "  next  "}}},
		{"CR updates", []step{{"10%\r20%\r", "20%"}, {"30%", "30%"}, {"\r", "30%"}}},
		{"exact and over limit", []step{{strings.Repeat("构", 199) + wide[:2], strings.Repeat("构", 199)},
			{wide[2:], strings.Repeat("构", 199) + wide}, {"字", "…" + strings.Repeat("构", 197) + wide + "字"}}},
		{"massive line and split at both ends", []step{{strings.Repeat(wide, 8192) + "abc" + wide[:3], "…" + strings.Repeat(wide, 196) + "abc"},
			{wide[3:], "…" + strings.Repeat(wide, 195) + "abc" + wide}, {"\n", "…" + strings.Repeat(wide, 195) + "abc" + wide}, {"fresh", "fresh"}}},
		{"incomplete then valid", []step{{"old\n" + wide[:2], "old"}, {wide[2:], wide}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tail shellLastLine
			for _, step := range tc.steps {
				tail.write([]byte(step.chunk))
				got := tail.snapshot()
				if step.want == "" {
					require.Nil(t, got)
				} else {
					require.NotNil(t, got)
					require.Equal(t, step.want, *got)
				}
				require.LessOrEqual(t, cap(tail.current.bytes), maxShellLineBytes)
				require.LessOrEqual(t, cap(tail.last.bytes), maxShellLineBytes)
			}
		})
	}
}
