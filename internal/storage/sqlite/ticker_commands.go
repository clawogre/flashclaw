package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

const (
	tickerCommandStreamBytes = 2048
	tickerEventWireBudget    = 1600
	// Covers envelope and provider message framing after encoding.
	tickerBatchWireOverhead = 320
	// Covers result keys, time, status, exit code and empty streams.
	tickerResultWireOverhead = 220
)

func tickerEventWireSize(event conversation.TickerEvent) int {
	inner, _ := json.Marshal(event)
	wire, _ := json.Marshal(string(inner))
	return len(wire) - 2
}

func tickerEventBudget(event TimerEvent) int {
	base := toTickerEvent(event)
	base.Result = nil
	size := tickerEventWireSize(base)
	if event.hasCommand {
		return max(tickerEventWireBudget, size+tickerResultWireOverhead)
	}
	return size
}

func presentTickerResult(event TimerEvent, result conversation.TickerCommandResult) *conversation.TickerCommandResult {
	wire := toTickerEvent(event)
	wire.Result = &result
	budget := tickerEventBudget(event)
	if tickerEventWireSize(wire) <= budget {
		return &result
	}

	// Keep the event and outcome even if process output is mostly escaped
	// characters. Divide the remaining encoded bytes between both streams.
	stdout, stderr := result.Stdout, result.Stderr
	result.Stdout, result.Stderr, result.Truncated = "", "", true
	available := max(0, budget-tickerEventWireSize(wire))
	result.Stdout = tickerOutputPrefix(stdout, available/2)
	result.Stderr = tickerOutputPrefix(stderr, available-tickerOutputWireSize(result.Stdout))
	result.Stdout = tickerOutputPrefix(stdout, available-tickerOutputWireSize(result.Stderr))
	return &result
}

func tickerOutputWireSize(text string) int {
	inner, _ := json.Marshal(text)
	wire, _ := json.Marshal(string(inner))
	return len(wire) - 6
}

func tickerOutputPrefix(text string, budget int) string {
	// Search byte offsets, then round down to a complete UTF-8 prefix.
	low, high := 0, len(text)
	for low < high {
		mid := low + (high-low+1)/2
		if tickerOutputWireSize(text[:tickerRuneBoundary(text, mid)]) <= budget {
			low = mid
		} else {
			high = mid - 1
		}
	}
	return text[:tickerRuneBoundary(text, low)]
}

func tickerRuneBoundary(text string, n int) int {
	for n < len(text) && !utf8.RuneStart(text[n]) {
		n--
	}
	return n
}

func capTickerOutput(text string) (string, bool) {
	valid := strings.ToValidUTF8(text, "\uFFFD")
	if len(valid) > tickerCommandStreamBytes {
		return valid[:tickerRuneBoundary(valid, tickerCommandStreamBytes)], true
	}
	return valid, text != valid
}

func (h *TextHistory) prepareTickerEvents(ctx context.Context, key conversation.Key, target EventTarget, limit int) ([]TimerEvent, error) {
	if limit < 1 || limit > 8 {
		return nil, errors.New("invalid ticker claim size")
	}
	events, err := h.store.TickerEvents(ctx, h.scope, limit, false)
	if err != nil || !slices.ContainsFunc(events, func(e TimerEvent) bool { return e.hasCommand }) {
		return events, err
	}
	room, ok := conversation.TickerRequestRoom(ctx)
	if !ok {
		room = tickerBatchWireOverhead + (tickerEventWireBudget+tickerResultWireOverhead+1)*limit
	}
	room -= tickerBatchWireOverhead
	for i, event := range events {
		room -= tickerEventBudget(event) + 1
		if room < 0 {
			events = events[:i]
			break
		}
	}
	for i := range events {
		event := &events[i]
		if event.hasCommand && event.Result == nil {
			if err := h.prepareTickerCommand(ctx, key, target, event); err != nil {
				return nil, err
			}
		}
	}
	return events, nil
}

func checkTickerCommandTurn(ctx context.Context, q *db.Queries, scope Scope, turnID int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if turnID != 0 {
		_, err := nextStep(ctx, q, scope.id, turnID)
		return err
	}
	return nil
}

func (h *TextHistory) prepareTickerCommand(ctx context.Context, key conversation.Key, target EventTarget, event *TimerEvent) error {
	// Channel workers serialize turns. Also prevent overlapping execution if
	// two history adapters in this process prepare the same event.
	if _, running := h.store.tickerCommands.LoadOrStore(event.ID, struct{}{}); running {
		return ErrConflict
	}
	defer h.store.tickerCommands.Delete(event.ID)
	if err := h.check(ctx, key); err != nil {
		return err
	}
	q := h.store.queries
	if err := checkTickerCommandTurn(ctx, q, h.scope, target.TurnID); err != nil {
		return err
	}
	row, err := q.GetTickerCommand(ctx, db.GetTickerCommandParams{
		ConversationID: h.scope.id, EventID: event.ID, Generation: target.Generation,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("load scoped ticker command: %w", err)
	}
	if row.CommandResult.Valid {
		var result conversation.TickerCommandResult
		if err := json.Unmarshal([]byte(row.CommandResult.String), &result); err != nil {
			return errors.New("decode saved ticker command result")
		}
		event.Result = presentTickerResult(*event, result)
		return nil
	}
	if !row.Command.Valid || !conversation.ValidTickerShellCommand(row.Command.String) {
		return errors.New("invalid saved ticker command")
	}
	if h.runTickerCommand == nil {
		return errors.New("ticker command runner unavailable")
	}
	result, err := h.runTickerCommand(ctx, row.Command.String)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("ticker command execution interrupted")
	}
	var stdoutTruncated, stderrTruncated bool
	result.Stdout, stdoutTruncated = capTickerOutput(result.Stdout)
	result.Stderr, stderrTruncated = capTickerOutput(result.Stderr)
	result.Truncated = result.Truncated || stdoutTruncated || stderrTruncated
	payload, err := json.Marshal(result)
	if err != nil {
		return errors.New("encode ticker command result")
	}
	if err := h.check(ctx, key); err != nil {
		return err
	}
	if err := h.store.write(ctx, func(q *db.Queries) error {
		if err := checkTickerCommandTurn(ctx, q, h.scope, target.TurnID); err != nil {
			return err
		}
		return changed(q.SaveTickerCommandResult(ctx, db.SaveTickerCommandResultParams{
			ConversationID: h.scope.id, EventID: event.ID, Generation: target.Generation,
			CommandResult: sql.NullString{String: string(payload), Valid: true},
		}))
	}); err != nil {
		return fmt.Errorf("save ticker command result: %w", err)
	}
	event.Result = presentTickerResult(*event, result)
	return nil
}
