package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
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

// This fixture keeps the transport and byte limit small but uses the real
// provider recovery helper, deferred dispatch gate and session compaction.
type tickerRecoveryFixture struct {
	complete func(context.Context, []conversation.Message) (string, error)
}

func (m tickerRecoveryFixture) Complete(ctx context.Context, input []conversation.Message) (string, error) {
	return m.complete(ctx, input)
}

func (tickerRecoveryFixture) Summarize(context.Context, string) (string, error) {
	return "short synthetic summary", nil
}

func TestTimerRequestFileLogShowsActualSessionCompaction(t *testing.T) {
	const budget = 2048
	const eventText = "synthetic scheduled event"
	const turnID = "fixture-timer-compaction"
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx := servicelog.WithTurn(servicelog.WithLogger(t.Context(), daily.Logger()), turnID)
	store, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: 42}
	identity := storetest.TelegramIdentity(key)
	bound := storetest.Bind(t, channels, identity, key)
	history := bound.History
	oldID, err := history.BeginTurn(ctx, key, strings.Repeat("q", 1800))
	require.NoError(t, err)
	require.NoError(t, history.FinishTurn(ctx, key, oldID, "old answer"))
	scope, err := store.Lookup(ctx, identity, func(_ context.Context, candidate sqlite.Identity) error {
		if candidate != identity {
			return sqlite.ErrNotFound
		}
		return nil
	})
	require.NoError(t, err)
	due := time.Now().Truncate(time.Second)
	require.NoError(t, history.SetTicker(ctx, key, conversation.Ticker{
		Name: "fixture", Description: eventText + strings.Repeat("雪", 100), NextAt: due, ExpiresAt: &due, IntervalMinutes: 3,
	}))
	fired, err := store.FireTickers(ctx, scope, due, 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)

	m := tickerRecoveryFixture{complete: func(ctx context.Context, input []conversation.Message) (string, error) {
		_, recoverPrefix := conversation.ModelPrefixRecovery(ctx, len(input))
		require.NotNil(t, recoverPrefix)
		encode := func() ([]byte, error) { return json.Marshal(input) }
		ctx = conversation.WithTickerRequestProbe(ctx, func(text string) error {
			candidate := append(append([]conversation.Message(nil), input...), conversation.Message{Role: "user", Content: text})
			body, err := json.Marshal(candidate)
			if err == nil && len(body) > budget {
				return &conversation.RequestBudgetExceeded{Cause: conversation.ErrTickerRequestRoom, Check: "fixture_wire", Unit: "bytes", Value: int64(len(body)), Limit: budget}
			}
			return err
		})
		body, err := conversation.PrepareModelRequest(ctx, func() int { return budget }, func(batch []string) {
			for _, text := range batch {
				input = append(input, conversation.Message{Role: "user", Content: text})
			}
		}, encode, encode, func(retry func() ([]byte, error)) ([]byte, error) {
			return EncodeWithPrefixRecovery(ctx, retry, &recoverPrefix, func(prefix []conversation.Message) error {
				input = prefix
				return nil
			})
		})
		if err != nil {
			return "", err
		}
		assert.Contains(t, string(body), "short synthetic summary")
		assert.Contains(t, string(body), eventText)
		assert.NotContains(t, string(body), "old answer")
		dispatch, release, err := conversation.DispatchModelRequest(ctx)
		if err != nil {
			return "", err
		}
		defer release()
		conversation.MarkValidatedFinal(dispatch)
		return "timer response", nil
	}}
	reply, id, err := conversation.New(m, history, key).ReplyToTicker(ctx, history.PrepareTickerTurn(nil))
	require.NoError(t, err)
	assert.Equal(t, "timer response", reply)
	assert.Greater(t, id, oldID)

	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var stages []string
	for _, path := range paths {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			msg, _ := row["msg"].(string)
			switch msg {
			case "model request prefix recovery started":
				assert.Equal(t, "timer_event_request_room", row["reason"])
				assert.Equal(t, "bytes", row["budget_unit"])
				assert.EqualValues(t, budget, row["budget_limit"])
				assert.Greater(t, row["budget_value"].(float64), float64(budget))
			case "history compaction summarizing":
				assert.Equal(t, "request_prefix_recovery", row["trigger"])
				assert.EqualValues(t, 0, row["compact_after_id"])
				assert.EqualValues(t, oldID, row["compact_through_id"])
				assert.EqualValues(t, oldID, row["retain_through_id"])
			case "history compaction finished":
				assert.Equal(t, "applied", row["outcome"])
				assert.Equal(t, "saved", row["save"])
				assert.Greater(t, row["before_history_tokens"].(float64), row["after_history_tokens"].(float64))
			case "compaction context rebuild", "model request prefix recovery finished":
				assert.Equal(t, true, row["success"])
			default:
				continue
			}
			assert.Equal(t, turnID, row["turn_id"])
			stages = append(stages, msg)
		}
	}
	assert.Equal(t, []string{"model request prefix recovery started", "history compaction summarizing", "history compaction finished",
		"compaction context rebuild", "model request prefix recovery finished"}, stages)
}

func TestPrefixRecoveryCanRunAgainOnlyInLaterToolRounds(t *testing.T) {
	overBudget := &conversation.RequestBudgetExceeded{Cause: &LocalImageTokenOverflow{}, Check: "image_request_estimate", Unit: "estimated_tokens", Value: 420, Limit: 400}
	calls, applied := 0, 0
	recovery := NewRequestPrefixRecovery(func() ([]conversation.Message, error) {
		calls++
		if calls == 3 {
			return nil, conversation.ErrRequestPrefixUnchanged
		}
		return []conversation.Message{{Role: "assistant", Content: "prior summary"}}, nil
	})
	encode := func() ([]byte, error) { return nil, overBudget }
	replace := func(prefix []conversation.Message) error {
		require.Len(t, prefix, 1)
		applied++
		return nil
	}
	for round := range 4 {
		for range 2 {
			_, err := recovery.Encode(t.Context(), encode, replace)
			require.ErrorIs(t, err, overBudget)
			require.ErrorContains(t, err, "budget_value=420, budget_limit=400, budget_unit=estimated_tokens")
		}
		require.Equal(t, min(round+1, 3), calls)
		require.Equal(t, min(round+1, 2), applied)
		recovery.NextToolRound()
	}
}

func TestExplicitImageInputBudgetDoesNotChangeChatBudget(t *testing.T) {
	var fixture bytes.Buffer
	require.NoError(t, png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 8, 8))))
	img, err := vision.Read(&fixture)
	require.NoError(t, err)
	parts := map[int][]vision.ModelImage{0: {img.ForModel()}}
	budget := ImageRequestBudget{ChatTokenBudget: 200_000, UnknownModelTokensPerImage: 100}
	count := func(string) (int64, bool) { return 200_901, true }
	err = budget.CheckImageTokens("unknown", parts, "fixture", count)
	require.ErrorContains(t, err, "budget_value=201001, budget_limit=200000, budget_unit=estimated_tokens")
	budget.InputTokenLimit = 320_000
	require.NoError(t, budget.CheckImageTokens("unknown", parts, "fixture", count))
	require.EqualValues(t, 200_000, budget.ChatTokenBudget)
}
