package chatcommands

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEffortMenuMarksOnlyManualSelection(t *testing.T) {
	for _, tc := range []struct {
		name, ref, effort string
		want              []string
	}{
		{"follow global", "", "", nil}, {"fixed high", "p/A", "high", []string{"high"}}, {"fixed default", "p/A", "default", []string{"default"}}, {"different model", "p/B", "high", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, choices := EffortMenu("p/A", []string{"high"}, tc.ref, tc.effort)
			var marked []string
			for _, choice := range choices {
				if strings.HasPrefix(choice.Label, "✓ ") {
					marked = append(marked, choice.Effort)
				}
			}
			assert.Equal(t, tc.want, marked)
		})
	}
}
