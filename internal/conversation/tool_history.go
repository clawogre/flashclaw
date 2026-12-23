package conversation

import (
	"context"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
	"flashclaw/internal/tracing"
)

const missingToolResult = "Synthetic tool result: result not recorded; execution status unknown."

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type RecordedToolCall struct {
	ToolCall
	Erased   bool     `json:"erased,omitempty"`
	Result   *string  `json:"result"`
	ImageIDs []string `json:"-"`
}

func (c RecordedToolCall) HistoryResult() string {
	if c.Erased {
		return "Synthetic tool result: historical tool payload erased."
	}
	if c.Result == nil {
		return missingToolResult
	}
	return *c.Result
}

type ToolRound struct {
	Calls []RecordedToolCall `json:"calls"`
}

type StoredToolRound struct {
	// InputBytes locates the round in the turn's accumulated user input.
	InputBytes int
	Text       string
	ToolRound
}

type toolHistoryKey struct{}

type toolRoundTextSinkKey struct{}

// WithToolRoundTextSink supplies an optional presentation callback for visible
// assistant text in an accepted tool round. It runs synchronously before dispatch.
func WithToolRoundTextSink(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, toolRoundTextSinkKey{}, report)
}

type toolHistory struct {
	store  ContextStore
	key    Key
	turnID *int64
}

func (s *Session) withToolHistory(ctx context.Context, turnID *int64) context.Context {
	return context.WithValue(ctx, toolHistoryKey{}, toolHistory{store: s.store, key: s.key, turnID: turnID})
}

type boundToolOriginKey struct{}

type boundToolOrigin struct {
	key Key
	id  int64
}

// WithBoundToolOrigin transfers only the trusted native row and scope into
// a dispatch context. The channel's cancellation and grants remain bound
// to that context, and the live turn-history writer is not transferred.
func WithBoundToolOrigin(ctx, turn context.Context) context.Context {
	h, ok := turn.Value(toolHistoryKey{}).(toolHistory)
	var origin boundToolOrigin
	if ok {
		origin = boundToolOrigin{key: h.key, id: *h.turnID}
	}
	return context.WithValue(ctx, boundToolOriginKey{}, origin)
}

// PersistedToolTurn returns the current session's saved turn for a native
// tool dispatch. The row is not supplied by the model or by event text.
func PersistedToolTurn(ctx context.Context, key Key) int64 {
	if origin, bound := ctx.Value(boundToolOriginKey{}).(boundToolOrigin); bound {
		if origin.key != key {
			return 0
		}
		return origin.id
	}
	h, ok := ctx.Value(toolHistoryKey{}).(toolHistory)
	if !ok || h.key != key {
		return 0
	}
	return *h.turnID
}

// LogToolExecution distinguishes provider dispatch from synthetic outputs for
// skipped calls. Tool arguments and output never belong in these events.
func LogToolExecution(ctx context.Context, call ToolCall, position int, outcome, reason string) {
	logToolCall(ctx, call, position, "execution", outcome, zap.String("reason", reason))
}

// LogRemainingToolsSkipped records calls in a batch abandoned by a provider.
func LogRemainingToolsSkipped(ctx context.Context, calls []ToolCall, from int, reason string) {
	for i := from; i < len(calls); i++ {
		LogToolExecution(ctx, calls[i], i, "skipped", reason)
	}
}

func logToolCall(ctx context.Context, call ToolCall, position int, stage, outcome string, fields ...zap.Field) {
	base := []zap.Field{zap.String("tool_call_id", call.ID), zap.String("tool", call.Name), zap.Int("position", position),
		zap.String("stage", stage), zap.String("outcome", outcome)}
	if h, ok := ctx.Value(toolHistoryKey{}).(toolHistory); ok && *h.turnID != 0 {
		base = append(base, zap.Int64("storage_turn_id", *h.turnID))
	}
	servicelog.Debug(ctx, "tool call lifecycle", append(base, fields...)...)
}

// RecordToolRound saves an accepted batch, reports its visible text, and returns
// a recorder for its results by call position. Standalone calls skip the save.
func RecordToolRound(ctx context.Context, text string, calls []ToolCall) (func(int, string) error, error) {
	for i, call := range calls {
		logToolCall(ctx, call, i, "request", "accepted")
	}
	if err := ctx.Err(); err != nil {
		for i, call := range calls {
			LogToolExecution(ctx, call, i, "skipped", "context_ended")
		}
		return nil, WorkInterruption(ctx, err)
	}
	record := func(i int, _ string) error {
		if i >= 0 && i < len(calls) {
			logToolCall(ctx, calls[i], i, "result_store", "skipped", zap.String("reason", "no_stored_turn"))
		}
		return nil
	}
	if h, ok := ctx.Value(toolHistoryKey{}).(toolHistory); ok && *h.turnID != 0 {
		done := observeTurnPersistence(ctx)
		roundID, err := h.store.SaveToolRound(ctx, h.key, *h.turnID, text, calls)
		done()
		if err != nil {
			for i, call := range calls {
				logToolCall(ctx, call, i, "round_store", "failed", zap.Error(err))
				LogToolExecution(ctx, call, i, "skipped", "round_not_saved")
			}
			tracing.Persistence(ctx, "history.tool_round", "failed")
			return nil, &sessionError{ErrHistory, "save tool calls", err}
		}
		tracing.Persistence(ctx, "history.tool_round", "saved")
		for i, call := range calls {
			logToolCall(ctx, call, i, "round_store", "saved", zap.Int64("tool_round_id", roundID))
		}
		record = func(position int, output string) error {
			// Cancellation can arrive after a tool already performed an effect.
			// Give its output a bounded chance to reach SQLite before returning.
			writeCtx, cancel := context.WithTimeout(ShutdownGrace(context.WithoutCancel(ctx)), 5*time.Second)
			defer cancel()
			defer observeTurnPersistence(ctx)()
			var err error
			if store, ok := h.store.(interface {
				SaveToolResultImages(context.Context, Key, int64, int64, int, string, []string) error
			}); ok && position >= 0 && position < len(calls) {
				var ids []string
				if id := (RecordedToolCall{ToolCall: calls[position], Result: &output}).legacyRetrievedImageID(); id != "" {
					ids = []string{id}
				}
				err = store.SaveToolResultImages(writeCtx, h.key, *h.turnID, roundID, position, output, ids)
			} else {
				err = h.store.SaveToolResult(writeCtx, h.key, *h.turnID, roundID, position, output)
			}
			if position >= 0 && position < len(calls) {
				outcome := "saved"
				if err != nil {
					outcome = "failed"
				}
				logToolCall(ctx, calls[position], position, "result_store", outcome, zap.Int64("tool_round_id", roundID), zap.Error(err))
			}
			if err != nil {
				tracing.Persistence(ctx, "history.tool_result", "failed")
				return &sessionError{ErrHistory, "save tool result", err}
			}
			tracing.Persistence(ctx, "history.tool_result", "saved")
			return nil
		}
	}
	if report, _ := ctx.Value(toolRoundTextSinkKey{}).(func(string)); report != nil && len(calls) != 0 && ctx.Err() == nil && strings.TrimSpace(text) != "" {
		report(text)
	}
	return record, nil
}

// ToolCallIDs assigns distinct IDs within a request when a provider reuses an
// ID from an earlier turn. The stored call always retains its original ID.
type ToolCallIDs struct {
	used map[string]bool
	next int
}

func (ids *ToolCallIDs) Add(id string) string {
	if ids.used == nil {
		ids.used = make(map[string]bool)
	}
	for ids.used[id] {
		ids.next++
		id = "call_flashclaw_" + strconv.Itoa(ids.next)
	}
	ids.used[id] = true
	return id
}
