package vision

import (
	"errors"
	"testing"
)

func TestEstimateTokens(t *testing.T) {
	for _, tc := range []struct {
		model, detail string
		w, h, tokens  int
		wantErr       error
	}{
		{"gpt-4o", "high", 1024, 1024, 765, nil},
		{"gpt-4o", "auto", 2048, 4096, 1105, nil},
		{"gpt-4o", "low", 8192, 100, 85, nil},
		{"gpt-4o", "original", 256, 100, 0, ErrUnsupportedDetail},
		{"gpt-5.4", "", 2048, 2048, 3000, nil},
		{"gpt-5.4", "low", 2048, 2048, 4916, nil},
		{"gpt-5.5", "auto", 2048, 2048, 4916, nil},
		{"gpt-6-astra", "high", 1024, 1024, 1229, nil},
		{"gpt-6-astra", "high", 2048, 2048, 3000, nil},
		{"gpt-6-astra", "high", 4096, 512, 2458, nil},
		{"gpt-6-astra", "original", 8192, 8192, 0, ErrExcessImagePatches},
		{"gpt-5.2-codex", "auto", 1024, 1024, 0, ErrUnknownTokenRule},
	} {
		t.Run(tc.model+"/"+tc.detail, func(t *testing.T) {
			got, err := EstimateTokens(tc.model, tc.detail, tc.w, tc.h)
			if got != tc.tokens || !errors.Is(err, tc.wantErr) {
				t.Fatalf("%dx%d: got %d, %v; want %d, %v", tc.w, tc.h, got, err, tc.tokens, tc.wantErr)
			}
		})
	}
}
