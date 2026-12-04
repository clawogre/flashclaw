package conversation

import (
	"context"
	"strconv"
	"strings"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

const missingToolResult = "Synthetic tool result: result not recorded; execution status unknown."

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type RecordedToolCall struct {
	ToolCall
	Result *string `json:"result"`
}

func (c RecordedToolCall) HistoryResult() string {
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
	session *Session
	turnID  int64
}

func (s *Session) withToolHistory(ctx context.Context, turnID int64) context.Context {
	return context.WithValue(ctx, toolHistoryKey{}, toolHistory{s, turnID})
}

// RecordToolRound saves an accepted batch, reports its visible text, and returns
// a recorder for its results by call position. Standalone calls skip the save.
func RecordToolRound(ctx context.Context, text string, calls []ToolCall) (func(int, string) error, error) {
	if err := ctx.Err(); err != nil {
		return nil, WorkInterruption(ctx, err)
	}
	record := func(int, string) error { return nil }
	if h, ok := ctx.Value(toolHistoryKey{}).(toolHistory); ok {
		s := h.session
		done := observeTurnPersistence(ctx)
		roundID, err := s.store.SaveToolRound(ctx, s.key, h.turnID, text, calls)
		done()
		if err != nil {
			tracing.Persistence(ctx, "history.tool_round", "failed")
			return nil, &sessionError{ErrHistory, "save tool calls", err}
		}
		tracing.Persistence(ctx, "history.tool_round", "saved")
		record = func(position int, output string) error {
			// Cancellation can arrive after a tool already performed an effect.
			// Give its output a bounded chance to reach SQLite before returning.
			writeCtx, cancel := context.WithTimeout(ShutdownGrace(context.WithoutCancel(ctx)), 5*time.Second)
			defer cancel()
			defer observeTurnPersistence(ctx)()
			if err := s.store.SaveToolResult(writeCtx, s.key, h.turnID, roundID, position, output); err != nil {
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
