package model

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/vision"
)

func TestPrefixRecoveryLogsTheActualBudgetComparison(t *testing.T) {
	var fixture bytes.Buffer
	require.NoError(t, png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 8, 8))))
	img, err := vision.Read(&fixture)
	require.NoError(t, err)
	parts := map[int][]vision.ModelImage{0: {img.ForModel()}}
	input := openAIRequest{Model: "fixture-model", imageBudget: ImageRequestBudget{MaxBytes: 64}, Messages: []openAIMessage{{Role: "user"}}}
	input.setImages(0, "fixture attachment", parts[0])
	wire, err := input.marshalWireRequest()
	require.NoError(t, err)
	require.Greater(t, len(wire), 64)
	tickerInput := input
	tickerInput.imageBudget.MaxBytes = len(wire)
	_, err = tickerInput.encodeForBudget(true)
	require.NoError(t, err)
	tickerInput.Messages = append(tickerInput.Messages, openAIMessage{Role: "user", Content: new("fixture timer event")})
	tickerWire, err := tickerInput.marshalWireRequest()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, reason, check, unit string
		value, limit              int
		fail                      func() error
	}{
		{"native image token estimate", "image_request_over_budget", "image_request_estimate", "estimated_tokens", 107, 100, func() error {
			budget := ImageRequestBudget{ChatTokenBudget: 100, UnknownModelTokensPerImage: 37}
			return budget.CheckImageTokens("unknown", parts, "fixture", func(string) (int64, bool) { return 70, true })
		}},
		{"serialized native image", "image_request_over_budget", "image_request_wire", "bytes", len(wire), 64, func() error {
			_, err := input.encodeForBudget(true)
			return err
		}},
		{"timer event candidate", "timer_event_request_room", "image_request_wire", "bytes", len(tickerWire), len(wire), func() error {
			_, err := tickerInput.encodeForBudget(true)
			if err == nil {
				return nil
			}
			return conversation.TickerRequestOverBudget(err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			ctx := servicelog.WithLogger(t.Context(), daily.Logger())
			before := true
			recoverPrefix := func() ([]conversation.Message, error) { return nil, nil }
			_, err = EncodeWithPrefixRecovery(ctx, func() ([]byte, error) {
				if before {
					return nil, tc.fail()
				}
				return []byte("rebuilt"), nil
			}, &recoverPrefix, func([]conversation.Message) error { before = false; return nil })
			require.NoError(t, err)
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			body, err := os.ReadFile(paths[0])
			require.NoError(t, err)
			lines := bytes.Split(bytes.TrimSpace(body), []byte("\n"))
			require.Len(t, lines, 2)
			assert.Contains(t, string(lines[0]), `"reason":"`+tc.reason+`"`)
			assert.Contains(t, string(lines[0]), `"budget_check":"`+tc.check+`"`)
			assert.Contains(t, string(lines[0]), `"budget_unit":"`+tc.unit+`"`)
			assert.Contains(t, string(lines[0]), fmt.Sprintf(`"budget_value":%d`, tc.value))
			assert.Contains(t, string(lines[0]), fmt.Sprintf(`"budget_limit":%d`, tc.limit))
			assert.Contains(t, string(lines[1]), `"success":true`)
		})
	}
}
