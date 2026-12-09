package conversation

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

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
	Result   *string  `json:"result"`
	ImageIDs []string `json:"-"`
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
	turnID  *int64
}

func (s *Session) withToolHistory(ctx context.Context, turnID *int64) context.Context {
	return context.WithValue(ctx, toolHistoryKey{}, toolHistory{s, turnID})
}

// RecordToolRound saves an accepted batch, reports its visible text, and returns
// a recorder for its results by call position. Standalone calls skip the save.
func RecordToolRound(ctx context.Context, text string, calls []ToolCall) (func(int, string) error, error) {
	if err := ctx.Err(); err != nil {
		return nil, WorkInterruption(ctx, err)
	}
	record := func(int, string) error { return nil }
	if h, ok := ctx.Value(toolHistoryKey{}).(toolHistory); ok && *h.turnID != 0 {
		s := h.session
		done := observeTurnPersistence(ctx)
		roundID, err := s.store.SaveToolRound(ctx, s.key, *h.turnID, text, toolCallsForHistory(calls))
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
			var err error
			if store, ok := s.store.(interface {
				SaveToolResultImages(context.Context, Key, int64, int64, int, string, []string) error
			}); ok && position >= 0 && position < len(calls) {
				var ids []string
				if id := (RecordedToolCall{ToolCall: calls[position], Result: &output}).legacyRetrievedImageID(); id != "" {
					ids = []string{id}
				}
				err = store.SaveToolResultImages(writeCtx, s.key, *h.turnID, roundID, position, output, ids)
			} else {
				err = s.store.SaveToolResult(writeCtx, s.key, *h.turnID, roundID, position, output)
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

func toolCallsForHistory(calls []ToolCall) []ToolCall {
	var saved []ToolCall
	for i, call := range calls {
		args := LoggableToolArguments(call.Name, call.Arguments)
		if args != call.Arguments {
			if saved == nil {
				saved = slices.Clone(calls)
			}
			saved[i].Arguments = args
		}
	}
	if saved != nil {
		return saved
	}
	return calls
}
