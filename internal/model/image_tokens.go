package model

import (
	"encoding/json"
	"errors"
	"fmt"

	"flashclaw/internal/texttokens"
	"flashclaw/internal/vision"
)

// LocalImageTokenOverflow reports an estimated input budget breach before sending.
type LocalImageTokenOverflow struct{}

func (*LocalImageTokenOverflow) Error() string {
	return "model image request exceeds estimated input token limit"
}

func IsLocalImageOverflow(err error) bool {
	var bytes *LocalImageRequestOverflow
	var tokens *LocalImageTokenOverflow
	return errors.As(err, &bytes) || errors.As(err, &tokens)
}

// IsUnboundedSummaryInput identifies the inference operations that submit the
// complete selected history and leave input size enforcement to the provider.
func IsUnboundedSummaryInput(operation string) bool {
	return operation == "model.compaction" || IsBackgroundMemory(operation)
}

// IsBackgroundMemory reports whether the request generates a workspace note.
func IsBackgroundMemory(operation string) bool {
	switch operation {
	case "model.memory.day", "model.memory.week", "model.memory.month":
		return true
	default:
		return false
	}
}

// CheckImageTokens estimates the visible JSON structure and text with native
// image bytes omitted. Each typed image occurrence is charged at auto detail.
func (budget ImageRequestBudget) CheckImageTokens(name string, parts map[int][]vision.ModelImage, textRequest any, count texttokens.Counter) error {
	remaining := texttokens.ChatBudget(budget.ChatTokenBudget)
	for _, images := range parts {
		for _, img := range images {
			w, h := img.Dimensions()
			n, err := vision.EstimateTokens(name, "auto", w, h)
			if errors.Is(err, vision.ErrUnknownTokenRule) {
				if budget.UnknownModelTokensPerImage > 0 {
					n, err = budget.UnknownModelTokensPerImage, nil
				} else {
					n, err = vision.EstimateFallbackTokens(w, h)
				}
			}
			if err != nil {
				return fmt.Errorf("local image token estimate: %w", err)
			}
			// Saturate above the limit while still validating every part.
			if int64(n) > remaining {
				remaining = -1
			} else {
				remaining -= int64(n)
			}
		}
	}
	body, err := json.Marshal(textRequest)
	if err != nil {
		return errors.New("encode request for token estimation")
	}
	if texttokens.Estimate(count, string(body)) > remaining {
		return &LocalImageTokenOverflow{}
	}
	return nil
}
