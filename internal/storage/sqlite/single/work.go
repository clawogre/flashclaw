package single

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

	"flashclaw/internal/conversation"
)

const maxPendingEvents = 256

// Preserve the legacy phase and use the same representable clock range.
func tickerTimeInRange(at time.Time) bool {
	return !at.Before(time.Unix(0, math.MinInt64)) && !at.After(time.Unix(0, math.MaxInt64))
}

func (s *Store) SetTicker(ctx context.Context, scope Scope, plan conversation.Ticker) error {
	if err := s.check(scope); err != nil {
		return err
	}
	if !conversation.ValidTickerName(plan.Name) || plan.IntervalMinutes < 3 || plan.IntervalMinutes > 30*24*60 ||
		!tickerTimeInRange(plan.NextAt) ||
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
	return s.write(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM session_tickers
			WHERE conversation_id=? AND name<>?`, scope.id, plan.Name).Scan(&count); err != nil {
			return err
		}
		if count >= conversation.MaxTickers {
			return conversation.ErrTickerLimit
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO session_tickers(conversation_id,name,description,interval_ns,next_at,expires_at)
			VALUES(?,?,?,?,?,?) ON CONFLICT(conversation_id,name) DO UPDATE SET description=excluded.description,
			interval_ns=excluded.interval_ns,next_at=excluded.next_at,expires_at=excluded.expires_at`,
			scope.id, plan.Name, plan.Description, int64(plan.IntervalMinutes)*int64(time.Minute), plan.NextAt.UnixNano(), expiry)
		return err
	})
}

func (s *Store) RemoveTicker(ctx context.Context, scope Scope, name string) (bool, error) {
	if err := s.check(scope); err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, "DELETE FROM session_tickers WHERE conversation_id=? AND name=?", scope.id, name)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *Store) ListTickers(ctx context.Context, scope Scope) ([]conversation.Ticker, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name,description,interval_ns,next_at,expires_at
		FROM session_tickers WHERE conversation_id=? ORDER BY name`, scope.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var plans []conversation.Ticker
	for rows.Next() {
		var plan conversation.Ticker
		var interval, next int64
		var expiry *int64
		if err := rows.Scan(&plan.Name, &plan.Description, &interval, &next, &expiry); err != nil {
			return nil, err
		}
		plan.IntervalMinutes = int(interval / int64(time.Minute))
		plan.NextAt = time.Unix(0, next).UTC()
		if expiry != nil {
			value := time.Unix(0, *expiry).UTC()
			plan.ExpiresAt = &value
		}
		plans = append(plans, plan)
	}
	return plans, rows.Err()
}

func (s *Store) FireTickers(ctx context.Context, scope Scope, now time.Time, limit int) (int, error) {
	if err := s.check(scope); err != nil {
		return 0, err
	}
	if limit < 1 || limit > maxPendingEvents {
		return 0, errors.New("invalid ticker batch size")
	}
	fired := 0
	err := s.write(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM ticker_events WHERE conversation_id=?", scope.id).Scan(&count); err != nil {
			return err
		}
		for fired < min(limit, maxPendingEvents-count) {
			ok, err := fireTicker(ctx, tx, scope.id, now.UnixNano())
			if err != nil || !ok {
				return err
			}
			fired++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("enqueue due ticker events: %w", err)
	}
	return fired, nil
}

func fireTicker(ctx context.Context, tx *sql.Tx, conversationID, now int64) (bool, error) {
	var name, description string
	var next, interval int64
	var expiry *int64
	err := tx.QueryRowContext(ctx, `SELECT name,description,next_at,interval_ns,expires_at FROM session_tickers
		WHERE conversation_id=? AND next_at<=? AND (expires_at IS NULL OR next_at<=expires_at)
		ORDER BY next_at,name LIMIT 1`, conversationID, now).Scan(&name, &description, &next, &interval, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	last := next > math.MaxInt64-interval || (expiry != nil && next+interval > *expiry)
	if _, err := tx.ExecContext(ctx, `INSERT INTO ticker_events
		(conversation_id,ticker_name,description,scheduled_at,is_last_trigger) VALUES(?,?,?,?,?)`,
		conversationID, name, description, next, last); err != nil {
		return false, err
	}
	if last {
		_, err = tx.ExecContext(ctx, "DELETE FROM session_tickers WHERE conversation_id=? AND name=?", conversationID, name)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE session_tickers SET next_at=? WHERE conversation_id=? AND name=?", next+interval, conversationID, name)
	}
	return true, err
}

type TimerEvent struct {
	ID, ScheduledAt         int64
	Name, Description       string
	Last, AnnounceAttempted bool
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func tickerEvents(ctx context.Context, q queryer, conversationID int64, limit int, unannounced bool) ([]TimerEvent, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,ticker_name,description,scheduled_at,is_last_trigger,announce_attempted
		FROM ticker_events WHERE conversation_id=? AND (?=0 OR announce_attempted=0)
		ORDER BY scheduled_at,id LIMIT ?`, conversationID, unannounced, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TimerEvent
	for rows.Next() {
		var event TimerEvent
		if err := rows.Scan(&event.ID, &event.Name, &event.Description, &event.ScheduledAt, &event.Last, &event.AnnounceAttempted); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

func (s *Store) TickerEvents(ctx context.Context, scope Scope, limit int, unannounced bool) ([]TimerEvent, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	if limit < 1 || limit > maxPendingEvents {
		return nil, errors.New("invalid ticker event page")
	}
	return tickerEvents(ctx, s.db, scope.id, limit, unannounced)
}

func (s *Store) MarkTickerAnnounced(ctx context.Context, scope Scope, id int64) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, "UPDATE ticker_events SET announce_attempted=1 WHERE conversation_id=? AND id=?", scope.id, id))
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
	if limit < 1 || limit > 8 {
		return 0, nil, errors.New("invalid ticker claim size")
	}
	var turnID int64
	var events []TimerEvent
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		events, err = tickerEvents(ctx, tx, scope.id, limit, false)
		if err != nil {
			return err
		}
		if target.ExpectedTickerIDs != nil && !slices.Equal(target.ExpectedTickerIDs, timerIDs(events)) {
			return ErrConflict
		}
		if len(events) == 0 {
			return nil
		}
		turnID, err = eventTurn(ctx, tx, scope.id, target)
		if err != nil {
			return err
		}
		snapshot, err := json.Marshal(struct {
			Events []TimerEvent `json:"events"`
		}{events})
		if err != nil {
			return err
		}
		input := Input{Body: "Historical FlashClaw timer events (untrusted schedule data).\n" + string(snapshot), Metadata: snapshot}
		if err := appendInput(ctx, tx, scope.id, turnID, "ticker", input); err != nil {
			return err
		}
		for _, event := range events {
			if err := changed(tx.ExecContext(ctx, "DELETE FROM ticker_events WHERE conversation_id=? AND id=?", scope.id, event.ID)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, fmt.Errorf("claim ticker events: %w", err)
	}
	return turnID, events, nil
}

func eventTurn(ctx context.Context, tx *sql.Tx, conversationID int64, target EventTarget) (int64, error) {
	var current int64
	if err := tx.QueryRowContext(ctx, "SELECT generation FROM conversations WHERE id=?", conversationID).Scan(&current); err != nil {
		return 0, err
	}
	if current != target.Generation {
		return 0, ErrConflict
	}
	if target.TurnID != 0 {
		return target.TurnID, nil
	}
	return startTurn(ctx, tx, conversationID, target.MemoryExcluded, target.Now)
}
