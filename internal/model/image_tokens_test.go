package model

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestImageTokenFallbackIsLimitedToUnknownRules(t *testing.T) {
	var fixture bytes.Buffer
	if err := png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	img, err := vision.Read(&fixture)
	require.NoError(t, err)
	prepared := img.ForModel()
	parts := map[int][]vision.ModelImage{0: {prepared, prepared}}
	budget := ImageRequestBudget{UnknownModelTokensPerImage: math.MaxInt}
	for _, name := range []string{"gpt-6-astra", "gpt-6.2-astra", "gpt-6.2-sol"} {
		if err := budget.CheckImageTokens(name, parts, "fixture"); err != nil {
			t.Errorf("fallback displaced %s rule: %v", name, err)
		}
	}
	var overflow *LocalImageTokenOverflow
	if err := budget.CheckImageTokens("unknown", parts, "fixture"); !errors.As(err, &overflow) {
		t.Fatalf("large fallback did not safely exceed input budget: %v", err)
	}
	parts[0] = append(parts[0], vision.ModelImage{})
	if err := budget.CheckImageTokens("unknown", parts, "fixture"); !errors.Is(err, vision.ErrInvalidImage) || IsLocalImageOverflow(err) {
		t.Fatalf("fallback or overflow swallowed invalid dimensions: %v", err)
	}
}
