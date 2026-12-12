package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

const (
	// Budget for the live heading and the provider's user-message framing.
	tickerBatchWireOverhead = 320
)

func tickerEventWireSize(event conversation.TickerEvent) int {
	inner, _ := json.Marshal(event)
	wire, _ := json.Marshal(string(inner))
	return len(wire) - 2
}

func (h *TextHistory) prepareTickerEvents(ctx context.Context, key conversation.Key, target EventTarget, limit int) ([]TimerEvent, error) {
	if limit < 1 || limit > 8 {
		return nil, errors.New("invalid ticker claim size")
	}
	events, err := h.store.TickerEvents(ctx, h.scope, limit, false)
	if err != nil || len(events) == 0 {
		return events, err
	}
	if probe := conversation.TickerRequestProbe(ctx); probe != nil {
		return h.fitTickerEvents(ctx, key, target, events, probe)
	}
	room, bounded := conversation.TickerRequestRoom(ctx)
	room -= tickerBatchWireOverhead
	for i := range events {
		event := &events[i]
		if needed := tickerEventWireSize(toTickerEvent(*event)) + 1; bounded && room < needed {
			return tickerBatchPrefix(events, i, tickerWireBudget(needed, room))
		}
		if event.Command != nil && event.Result == nil {
			if err := h.prepareTickerCommand(ctx, key, target, event); err != nil {
				return nil, err
			}
		}
		needed := tickerEventWireSize(toTickerEvent(*event)) + 1
		if bounded && room < needed {
			return tickerBatchPrefix(events, i, tickerWireBudget(needed, room))
		}
		room -= needed
	}
	return events, nil
}

func (h *TextHistory) fitTickerEvents(ctx context.Context, key conversation.Key, target EventTarget, events []TimerEvent, probe func(string) error) ([]TimerEvent, error) {
	fits := func(size int) error {
		return probe(h.renderTicker(toTickerEvents(events[:size])))
	}
	var lastBudgetErr error = conversation.ErrTickerRequestRoom
	for i := range events {
		event := &events[i]
		if event.Command == nil || event.Result != nil {
			continue
		}
		// Check the candidate before executing a command whose result is
		// not yet saved. A retry can then load the result without rerunning it.
		if err := fits(i + 1); err != nil {
			if !errors.Is(err, conversation.ErrTickerRequestRoom) {
				return nil, err
			}
			lastBudgetErr = err
			events = events[:i]
			break
		}
		if err := h.prepareTickerCommand(ctx, key, target, event); err != nil {
			return nil, err
		}
	}
	for size := len(events); size > 0; size-- {
		err := fits(size)
		if err == nil {
			return events[:size], nil
		}
		if !errors.Is(err, conversation.ErrTickerRequestRoom) {
			return nil, err
		}
		lastBudgetErr = err
	}
	return nil, lastBudgetErr
}

func tickerWireBudget(needed, room int) error {
	return &conversation.RequestBudgetExceeded{Cause: conversation.ErrTickerRequestRoom,
		Check: "ticker_event_wire_estimate", Unit: "estimated_bytes", Value: int64(needed), Limit: int64(room)}
}

func tickerBatchPrefix(events []TimerEvent, size int, budgetErr error) ([]TimerEvent, error) {
	if size == 0 {
		return nil, budgetErr
	}
	return events[:size], nil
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
		event.Result = &result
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
	result.BoundOutput()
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
	event.Result = &result
	return nil
}
