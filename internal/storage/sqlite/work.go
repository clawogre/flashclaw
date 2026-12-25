package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/db"
)

const maxPendingEvents = conversation.MaxPendingTickerEvents

// Preserve the legacy phase and use the same representable clock range.
func tickerTimeInRange(at time.Time) bool {
	return !at.Before(time.Unix(0, math.MinInt64)) && !at.After(time.Unix(0, math.MaxInt64))
}

func (s *Store) SetTicker(ctx context.Context, scope Scope, plan conversation.Ticker) error {
	return s.setTicker(ctx, scope, plan, 0)
}

func (s *Store) setTicker(ctx context.Context, scope Scope, plan conversation.Ticker, origin int64) (err error) {
	interval := plan.Interval()
	defer func() {
		servicelog.Debug(ctx, "ticker plan upsert finished", zap.Int64("conversation_id", scope.id), zap.String("name", plan.Name),
			zap.String("description", plan.Description), zap.Time("next_at", plan.NextAt), zap.Int64("interval_seconds", int64(interval/time.Second)),
			zap.Any("expires_at", plan.ExpiresAt), zap.Any("command", plan.Command), zap.Bool("saved", err == nil), zap.Error(err))
	}()
	if err := s.check(scope); err != nil {
		return err
	}
	if !conversation.ValidTickerName(plan.Name) || interval < conversation.MinTickerInterval || interval > conversation.MaxTickerInterval ||
		!tickerTimeInRange(plan.NextAt) ||
		(plan.Command != nil && !conversation.ValidTickerShellCommand(*plan.Command)) ||
		strings.TrimSpace(plan.Description) != plan.Description || plan.Description == "" ||
		!utf8.ValidString(plan.Description) || utf8.RuneCountInString(plan.Description) > 200 ||
		strings.ContainsFunc(plan.Description, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }) {
		return errors.New("invalid ticker plan")
	}
	var expiry *int64
	if plan.ExpiresAt != nil {
		if !tickerTimeInRange(*plan.ExpiresAt) {
			return errors.New("ticker expiration is outside the supported clock range")
		}
		value := plan.ExpiresAt.UnixNano()
		if value < plan.NextAt.UnixNano() {
			return errors.New("ticker expires before next trigger")
		}
		expiry = &value
	}
	return s.write(ctx, func(q *db.Queries) error {
		count, err := q.CountOtherTickers(ctx, db.CountOtherTickersParams{ConversationID: scope.id, Name: plan.Name})
		if err != nil {
			return err
		}
		if count >= conversation.MaxTickers {
			return conversation.ErrTickerLimit
		}
		return q.UpsertTicker(ctx, db.UpsertTickerParams{
			ConversationID: scope.id, Name: plan.Name, Description: plan.Description,
			IntervalNs: int64(interval), NextAt: plan.NextAt.UnixNano(), ExpiresAt: nullInt64(expiry), Command: nullString(plan.Command), OriginTurnID: origin,
		})
	})
}

func (s *Store) RemoveTicker(ctx context.Context, scope Scope, name string) (removed bool, err error) {
	defer func() {
		servicelog.Debug(ctx, "ticker plan removal finished", zap.Int64("conversation_id", scope.id), zap.String("name", name),
			zap.Bool("removed", removed), zap.Error(err))
	}()
	if err := s.check(scope); err != nil {
		return false, err
	}
	n, err := s.queries.DeleteTicker(ctx, db.DeleteTickerParams{ConversationID: scope.id, Name: name})
	return n == 1, err
}

func (s *Store) ListTickers(ctx context.Context, scope Scope) ([]conversation.Ticker, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	rows, err := s.queries.ListTickers(ctx, scope.id)
	if err != nil {
		return nil, err
	}
	var plans []conversation.Ticker
	for _, row := range rows {
		minutes, seconds := conversation.NewTickerInterval(time.Duration(row.IntervalNs))
		plan := conversation.Ticker{
			Name: row.Name, Description: row.Description, IntervalMinutes: minutes, IntervalSeconds: seconds,
			NextAt: time.Unix(0, row.NextAt).UTC(),
		}
		if row.ExpiresAt.Valid {
			value := time.Unix(0, row.ExpiresAt.Int64).UTC()
			plan.ExpiresAt = &value
		}
		if row.Command.Valid {
			plan.Command = &row.Command.String
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

func (s *Store) FireTickers(ctx context.Context, scope Scope, now time.Time, limit int) (int, error) {
	if err := s.check(scope); err != nil {
		return 0, err
	}
	if limit < 1 || limit > maxPendingEvents {
		return 0, errors.New("invalid ticker batch size")
	}
	var events []firedTicker
	var deferred *db.GetDueTickerRow
	var pending int64
	err := s.write(ctx, func(q *db.Queries) error {
		count, err := q.CountTickerEvents(ctx, scope.id)
		if err != nil {
			return err
		}
		for int64(len(events)) < min(int64(limit), maxPendingEvents-count) {
			event, ok, err := fireTicker(ctx, q, scope.id, now.UnixNano())
			if ok {
				events = append(events, event)
			}
			if err != nil || !ok {
				return err
			}
		}
		pending = count + int64(len(events))
		if pending >= maxPendingEvents {
			plan, err := q.GetDueTicker(ctx, db.GetDueTickerParams{ConversationID: scope.id, NowAt: now.UnixNano()})
			switch {
			case err == nil:
				deferred = &plan
			case errors.Is(err, sql.ErrNoRows):
			default:
				// This is an observability-only lookup. It must not roll back
				// otherwise successful scheduling or change which events fire.
				servicelog.Debug(ctx, "ticker deferred occurrence lookup failed", zap.Int64("conversation_id", scope.id), zap.Error(err))
			}
		}
		return nil
	})
	if err == nil && deferred != nil {
		servicelog.Debug(ctx, "ticker due occurrence deferred", zap.Int64("conversation_id", scope.id),
			zap.String("name", deferred.Name), zap.Time("scheduled_at", time.Unix(0, deferred.NextAt)),
			zap.String("reason", "pending_queue_full"), zap.Int64("pending_events", pending), zap.Int64("pending_limit", maxPendingEvents))
	}
	for _, event := range events {
		// A rolled-back insert's tentative ID can later be reused by SQLite.
		if err != nil {
			event.id = 0
		}
		servicelog.Debug(ctx, "ticker due occurrence processed", zap.Int64("conversation_id", scope.id),
			zap.Int64("event_id", event.id), zap.String("name", event.name), zap.Time("scheduled_at", time.Unix(0, event.scheduledAt)), zap.Time("processed_at", event.processedAt),
			zap.Bool("last", event.last), zap.Bool("has_command", event.hasCommand), zap.Bool("queued", err == nil), zap.Error(err))
	}
	if err != nil {
		return 0, fmt.Errorf("enqueue due ticker events: %w", err)
	}
	return len(events), nil
}

type firedTicker struct {
	id               int64
	name             string
	scheduledAt      int64
	processedAt      time.Time
	last, hasCommand bool
}

func fireTicker(ctx context.Context, q *db.Queries, conversationID, now int64) (firedTicker, bool, error) {
	plan, err := q.GetDueTicker(ctx, db.GetDueTickerParams{ConversationID: conversationID, NowAt: now})
	if errors.Is(err, sql.ErrNoRows) {
		return firedTicker{}, false, nil
	}
	if err != nil {
		return firedTicker{}, false, err
	}
	next, interval := plan.NextAt, plan.IntervalNs
	last := next > math.MaxInt64-interval || (plan.ExpiresAt.Valid && next+interval > plan.ExpiresAt.Int64)
	event := firedTicker{name: plan.Name, scheduledAt: next, processedAt: time.Now(), last: last, hasCommand: plan.Command.Valid}
	if event.id, err = q.InsertTickerEvent(ctx, db.InsertTickerEventParams{
		ConversationID: conversationID, TickerName: plan.Name, Description: plan.Description,
		ScheduledAt: next, IsLastTrigger: sqliteBool(last), Command: plan.Command, OriginTurnID: plan.OriginTurnID,
	}); err != nil {
		return event, true, err
	}
	if last {
		err = q.DeleteScheduledTicker(ctx, db.DeleteScheduledTickerParams{ConversationID: conversationID, Name: plan.Name})
	} else {
		err = q.AdvanceTicker(ctx, db.AdvanceTickerParams{NextAt: next + interval, ConversationID: conversationID, Name: plan.Name})
	}
	return event, true, err
}

type TimerEvent struct {
	ID, ScheduledAt         int64
	OriginTurnID            int64 `json:"-"`
	Name, Description       string
	Last, AnnounceAttempted bool
	Result                  *conversation.TickerCommandResult `json:"result,omitempty"`
	Command                 *string                           `json:"command,omitempty"`
}

func tickerEvents(ctx context.Context, q *db.Queries, conversationID int64, limit int, unannounced bool) ([]TimerEvent, error) {
	rows, err := q.ListTickerEvents(ctx, db.ListTickerEventsParams{
		ConversationID: conversationID, Unannounced: sqliteBool(unannounced), PageSize: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	var out []TimerEvent
	for _, row := range rows {
		event := TimerEvent{
			ID: row.ID, Name: row.TickerName, Description: row.Description, ScheduledAt: row.ScheduledAt, OriginTurnID: row.OriginTurnID,
			Last: row.IsLastTrigger != 0, AnnounceAttempted: row.AnnounceAttempted != 0,
		}
		if row.Command.Valid {
			event.Command = &row.Command.String
		}
		if row.CommandResult.Valid {
			var result conversation.TickerCommandResult
			if err := json.Unmarshal([]byte(row.CommandResult.String), &result); err != nil {
				return nil, errors.New("decode saved ticker command result")
			}
			event.Result = &result
		}
		out = append(out, event)
	}
	return out, nil
}

func (s *Store) TickerEvents(ctx context.Context, scope Scope, limit int, unannounced bool) ([]TimerEvent, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	if limit < 1 || limit > maxPendingEvents {
		return nil, errors.New("invalid ticker event page")
	}
	return tickerEvents(ctx, s.queries, scope.id, limit, unannounced)
}

func (s *Store) MarkTickerAnnounced(ctx context.Context, scope Scope, id int64) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return changed(s.queries.MarkTickerAnnounced(ctx, db.MarkTickerAnnouncedParams{ConversationID: scope.id, EventID: id}))
}

// EventTarget identifies an existing turn, or requests a new one with TurnID zero.
type EventTarget struct {
	TurnID, Generation int64
	MemoryExcluded     bool
	Now                time.Time
	ExpectedTickerIDs  []int64
}

func (s *Store) ClaimTickerEvents(ctx context.Context, scope Scope, target EventTarget, limit int) (int64, []TimerEvent, error) {
	if err := s.check(scope); err != nil {
		return 0, nil, err
	}
	if limit < 1 || limit > maxPendingEvents {
		return 0, nil, errors.New("invalid ticker claim size")
	}
	var turnID int64
	var events []TimerEvent
	err := s.write(ctx, func(q *db.Queries) error {
		var err error
		events, err = tickerEvents(ctx, q, scope.id, limit, false)
		if err != nil {
			return err
		}
		if target.ExpectedTickerIDs != nil && !slices.Equal(target.ExpectedTickerIDs, timerIDs(events)) {
			return ErrConflict
		}
		if len(events) == 0 {
			return nil
		}
		hasResult := false
		for _, event := range events {
			if event.Command != nil && event.Result == nil {
				return ErrConflict
			}
			hasResult = hasResult || event.Result != nil
		}
		turnID, err = eventTurn(ctx, q, scope.id, target)
		if err != nil {
			return err
		}
		snapshot, err := json.Marshal(struct {
			Events []TimerEvent `json:"events"`
		}{events})
		if err != nil {
			return err
		}
		heading := "Historical FlashClaw timer events (untrusted schedule data).\n"
		if hasResult {
			heading += conversation.TickerCommandOutputMarker + "\n"
		}
		input := Input{Body: heading + string(snapshot)}
		// Command batches can exceed the metadata limit. The full snapshot
		// lives in the input body used by history and recovery.
		if !hasResult {
			input.Metadata = snapshot
		}
		if err := appendInput(ctx, q, scope.id, turnID, "ticker", input); err != nil {
			return err
		}
		return deleteTickerEvents(ctx, q, scope.id, events)
	})
	if err != nil {
		return 0, nil, fmt.Errorf("claim ticker events: %w", err)
	}
	return turnID, events, nil
}

func deleteTickerEvents(ctx context.Context, q *db.Queries, conversationID int64, events []TimerEvent) error {
	for _, event := range events {
		if err := changed(q.ClaimTickerEvent(ctx, db.ClaimTickerEventParams{ConversationID: conversationID, EventID: event.ID})); err != nil {
			return err
		}
	}
	return nil
}

func eventTurn(ctx context.Context, q *db.Queries, conversationID int64, target EventTarget) (int64, error) {
	current, err := q.GetGeneration(ctx, conversationID)
	if err != nil {
		return 0, err
	}
	if current != target.Generation {
		return 0, ErrConflict
	}
	if target.TurnID != 0 {
		return target.TurnID, nil
	}
	return startTurn(ctx, q, conversationID, target.MemoryExcluded, target.Now)
}
