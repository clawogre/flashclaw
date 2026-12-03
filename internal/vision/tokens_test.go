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

func TestEstimateTokensProvisionalAliases(t *testing.T) {
	for _, profile := range []struct {
		alias, parent string
		high          int
	}{
		{"gpt-6.2-astra", "gpt-6-astra", 2458},
		{"gpt-6.2-sol", "gpt-5.6-sol", 615},
	} {
		t.Run(profile.alias, func(t *testing.T) {
			for _, tc := range []struct {
				detail     string
				w, h, want int
				wantErr    error
			}{
				{"high", 4096, 512, profile.high, nil},
				{"auto", 4096, 512, 2458, nil},
				{"", 4096, 512, 2458, nil},
				{"original", 4096, 512, 2458, nil},
				{"auto", 8192, 8192, 0, ErrExcessImagePatches},
				{"original", 8192, 8192, 0, ErrExcessImagePatches},
				{"unknown", 4096, 512, 0, ErrUnsupportedDetail},
				{"auto", 0, 512, 0, ErrInvalidImage},
			} {
				want, parentErr := EstimateTokens(profile.parent, tc.detail, tc.w, tc.h)
				got, err := EstimateTokens(profile.alias, tc.detail, tc.w, tc.h)
				if want != tc.want || !errors.Is(parentErr, tc.wantErr) || got != want || !errors.Is(err, parentErr) {
					t.Errorf("%q %dx%d: alias = %d, %v; parent = %d, %v; want %d, %v", tc.detail, tc.w, tc.h, got, err, want, parentErr, tc.want, tc.wantErr)
				}
			}
		})
	}
}

func TestEstimateTokensUnverifiedModelsStayUnknown(t *testing.T) {
	for _, model := range []string{
		"gpt-6.2", "gpt-6.2-terra", "gpt-6.1-terra", "gpt-6.1-sol", "gpt-6-sol", "gpt-6-luna",
		"gpt-6.2-astra-preview", "gpt-6.2-sol-2026-12-02", "gpt-6.2-sol-codex",
	} {
		if got, err := EstimateTokens(model, "auto", 4096, 512); got != 0 || !errors.Is(err, ErrUnknownTokenRule) {
			t.Errorf("%s: got %d, %v; want unknown rule", model, got, err)
		}
	}
}

func TestEstimateFallbackTokens(t *testing.T) {
	for _, tc := range []struct {
		name         string
		w, h, tokens int
		wantErr      error
	}{
		{"minimum", 1, 1, 256, nil},
		{"512 square", 512, 512, 308, nil},
		{"1024 square", 1024, 1024, 1229, nil},
		{"1080p", 1920, 1080, 2448, nil},
		{"4K", 3840, 2160, 9792, nil},
		{"partial patches on both axes", 513, 513, 347, nil},
		{"no patch cap", 65535, 65535, 5033165, nil},
		{"zero width", 0, 512, 0, ErrInvalidImage},
		{"negative height", 512, -1, 0, ErrInvalidImage},
		{"out of range", 65536, 512, 0, ErrInvalidImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EstimateFallbackTokens(tc.w, tc.h)
			if got != tc.tokens || !errors.Is(err, tc.wantErr) {
				t.Fatalf("%dx%d: got %d, %v; want %d, %v", tc.w, tc.h, got, err, tc.tokens, tc.wantErr)
			}
		})
	}
}
