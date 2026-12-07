package vision

import (
	"errors"
	"math"
)

var (
	ErrUnknownTokenRule   = errors.New("no documented image token rule for this model")
	ErrUnsupportedDetail  = errors.New("unsupported image detail for this model")
	ErrExcessImagePatches = errors.New("image exceeds the model patch limit after resizing")
)

type tokenRule struct {
	base, tile                               int
	lowSide, highSide, originalSide          int
	lowPatches, highPatches, originalPatches int
	multiplier100                            int
	auto                                     string
}

// Only documented model families and snapshots are listed. In particular,
// similarly named Codex variants do not inherit public GPT model rules.
// Source: https://developers.openai.com/api/docs/guides/images-vision#calculating-costs
func documentedRule(model string) (tokenRule, bool) {
	switch model {
	case "gpt-4o", "gpt-4.1", "gpt-4.1-2025-04-14":
		return tokenRule{base: 85, tile: 170, auto: "high"}, true
	case "gpt-4o-mini", "gpt-4o-mini-2024-07-18":
		return tokenRule{base: 2833, tile: 5667, auto: "high"}, true
	case "gpt-5.1":
		return tokenRule{base: 70, tile: 140, auto: "high"}, true
	case "gpt-4.1-mini", "gpt-4.1-mini-2025-04-14":
		return tokenRule{lowSide: 2048, highSide: 2048, lowPatches: 6144, highPatches: 6144, multiplier100: 162, auto: "high"}, true
	case "gpt-5.2":
		return tokenRule{lowSide: 2048, highSide: 2048, lowPatches: 6144, highPatches: 6144, multiplier100: 120, auto: "high"}, true
	case "gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano":
		return tokenRule{lowSide: 2048, highSide: 2048, originalSide: 6000, lowPatches: 6144, highPatches: 2500, originalPatches: 10000, multiplier100: 120, auto: "high"}, true
	case "gpt-5.5":
		return tokenRule{lowSide: 512, highSide: 2048, originalSide: 6000, highPatches: 2500, originalPatches: 10000, multiplier100: 120, auto: "original"}, true
	case "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna":
		return tokenRule{lowSide: 512, highSide: 2048, originalSide: 65535, highPatches: 2500, multiplier100: 120, auto: "original"}, true
	case "gpt-6-astra":
		return tokenRule{lowSide: 512, highSide: 65535, originalSide: 65535, highPatches: 2500, multiplier100: 120, auto: "original"}, true
	}
	return tokenRule{}, false
}

// EstimateTokens estimates image tokens from the actual image dimensions and
// the request's model and detail. It neither opens an image nor sends a request.
// It uses published rules with the exact provisional aliases noted below.
func EstimateTokens(model, detail string, width, height int) (int, error) {
	if !validTokenDimensions(width, height) {
		return 0, ErrInvalidImage
	}
	// Reuse these published profiles provisionally until the guide confirms
	// rules for the two exact model IDs.
	switch model {
	case "gpt-6.2-astra":
		model = "gpt-6-astra"
	case "gpt-6.2-sol":
		model = "gpt-5.6-sol"
	}
	rule, ok := documentedRule(model)
	if !ok {
		return 0, ErrUnknownTokenRule
	}
	if detail == "" || detail == "auto" {
		detail = rule.auto
	}
	if rule.tile != 0 {
		switch detail {
		case "low":
			return rule.base, nil
		case "high":
			width, height = fitLongSide(width, height, 2048)
			width, height = fitShortSide(width, height, 768)
			return rule.base + blockCount(width, height, 512)*rule.tile, nil
		default:
			return 0, ErrUnsupportedDetail
		}
	}
	var side, patchBudget int
	switch detail {
	case "low":
		side, patchBudget = rule.lowSide, rule.lowPatches
	case "high":
		side, patchBudget = rule.highSide, rule.highPatches
	case "original":
		side, patchBudget = rule.originalSide, rule.originalPatches
	default:
		return 0, ErrUnsupportedDetail
	}
	if side == 0 {
		return 0, ErrUnsupportedDetail
	}
	width, height = fitLongSide(width, height, side)
	const patch = 32
	patches := blockCount(width, height, patch)
	if patchBudget != 0 && patches > patchBudget {
		initial := math.Sqrt(float64(patch*patch*patchBudget) / (float64(width) * float64(height)))
		wide, tall := float64(width)*initial/patch, float64(height)*initial/patch
		adjusted := initial * min(max(1, math.Floor(wide))/wide, max(1, math.Floor(tall))/tall)
		// The documented multiples can land a tiny floating-point step below
		// the intended integer boundary; remove that arithmetic noise.
		w := max(1, int(math.Floor(float64(width)*adjusted+1e-9)))
		h := max(1, int(math.Floor(float64(height)*adjusted+1e-9)))
		patches = blockCount(w, h, patch)
		// The published formula assumes both sides cover at least one patch.
		// If an extremely narrow image has less, clamp the other dimension.
		if patches > patchBudget {
			if w >= h {
				w = min(w, patch*(patchBudget/blockCount(1, h, patch)))
			} else {
				h = min(h, patch*(patchBudget/blockCount(w, 1, patch)))
			}
			patches = blockCount(w, h, patch)
		}
	}
	if patches > 30000 {
		return 0, ErrExcessImagePatches
	}
	return (patches*rule.multiplier100 + 99) / 100, nil
}

// EstimateFallbackTokens estimates tokens for an image with no model-specific rule.
func EstimateFallbackTokens(width, height int) (int, error) {
	if !validTokenDimensions(width, height) {
		return 0, ErrInvalidImage
	}
	patches := blockCount(width, height, 32)
	return max(256, (6*patches+4)/5), nil
}

func validTokenDimensions(width, height int) bool {
	return width >= 1 && height >= 1 && width <= 65535 && height <= 65535
}

func blockCount(w, h, s int) int { return ((w + s - 1) / s) * ((h + s - 1) / s) }

func fitLongSide(w, h, limit int) (int, int)  { return scaleSide(w, h, limit, max(w, h)) }
func fitShortSide(w, h, limit int) (int, int) { return scaleSide(w, h, limit, min(w, h)) }
func scaleSide(w, h, limit, side int) (int, int) {
	if side <= limit {
		return w, h
	}
	return max(1, int(int64(w)*int64(limit)/int64(side))), max(1, int(int64(h)*int64(limit)/int64(side)))
}
