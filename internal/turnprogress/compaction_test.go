package turnprogress

import "testing"

func TestFormatEstimatedTokens(t *testing.T) {
	for _, tc := range []struct {
		tokens int64
		want   string
	}{
		{0, "0k"},
		{1, "0.001k"},
		{42, "0.042k"},
		{1_000, "1k"},
		{2_234, "2.2k"},
		{200_100, "200.1k"},
	} {
		if got := formatEstimatedTokens(tc.tokens); got != tc.want {
			t.Errorf("%d tokens formatted as %q, want %q", tc.tokens, got, tc.want)
		}
	}
}
