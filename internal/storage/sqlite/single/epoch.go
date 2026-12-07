package single

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type Epoch struct {
	ID, BaseThrough, OwnedAfter, StableThrough, MemorizedThrough int64
	Summary                                                      string
	MemorySafe                                                   bool
	ClosedAt                                                     *int64
	PendingDay                                                   *string
	PendingThrough                                               *int64
}

const epochColumns = `id,base_through_turn_id,owned_after_turn_id,stable_through_turn_id,
	memorized_through_turn_id,base_summary,base_summary_memory_safe,closed_at,pending_daily_day,pending_daily_through_turn_id`

func scanEpoch(row interface{ Scan(...any) error }) (Epoch, error) {
	var e Epoch
	err := row.Scan(&e.ID, &e.BaseThrough, &e.OwnedAfter, &e.StableThrough, &e.MemorizedThrough,
		&e.Summary, &e.MemorySafe, &e.ClosedAt, &e.PendingDay, &e.PendingThrough)
	return e, err
}

func (s *Store) ActiveEpoch(ctx context.Context, scope Scope) (Epoch, error) {
	if err := s.check(scope); err != nil {
		return Epoch{}, err
	}
	return scanEpoch(s.db.QueryRowContext(ctx, "SELECT "+epochColumns+
		" FROM context_epochs WHERE conversation_id=? AND closed_at IS NULL", scope.id))
}

func (s *Store) PendingEpochs(ctx context.Context, scope Scope, after int64, limit int) ([]Epoch, error) {
	return s.pendingEpochs(ctx, scope, after, limit, false)
}

func (s *Store) PendingDailyEpochs(ctx context.Context, scope Scope, after int64, limit int) ([]Epoch, error) {
	return s.pendingEpochs(ctx, scope, after, limit, true)
}

func (s *Store) pendingEpochs(ctx context.Context, scope Scope, after int64, limit int, prepared bool) ([]Epoch, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	if limit < 1 || limit > 256 || after < 0 {
		return nil, errors.New("invalid pending epoch page")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+epochColumns+` FROM context_epochs
		WHERE conversation_id=? AND id>? AND stable_through_turn_id>memorized_through_turn_id
		AND (?=0 OR pending_daily_day IS NOT NULL) ORDER BY id LIMIT ?`,
		scope.id, after, prepared, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var epochs []Epoch
	for rows.Next() {
		e, err := scanEpoch(rows)
		if err != nil {
			return nil, err
		}
		epochs = append(epochs, e)
	}
	return epochs, rows.Err()
}

func (s *Store) Compact(ctx context.Context, scope Scope, epochID, stable, covered int64, summary string, memorySafe bool, now time.Time) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		e, err := scanEpoch(tx.QueryRowContext(ctx, "SELECT "+epochColumns+
			" FROM context_epochs WHERE conversation_id=? AND closed_at IS NULL", scope.id))
		if err != nil {
			return err
		}
		if e.ID != epochID || e.StableThrough != stable || covered < e.BaseThrough || covered > stable {
			return ErrConflict
		}
		if err := checkBoundary(ctx, tx, scope.id, covered); err != nil {
			return err
		}
		var excluded bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM turns
			WHERE conversation_id=? AND id>? AND id<=? AND memory_excluded=1)`, scope.id, e.BaseThrough, covered).Scan(&excluded); err != nil {
			return err
		}
		return replaceEpoch(ctx, tx, scope.id, e.ID, covered, stable, summary, memorySafe && e.MemorySafe && !excluded, now)
	})
}

// Reset archives the active context and invalidates work from the previous generation.
func (s *Store) Reset(ctx context.Context, scope Scope, now time.Time) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := finishRunning(ctx, tx, scope.id, now); err != nil {
			return err
		}
		e, err := scanEpoch(tx.QueryRowContext(ctx, "SELECT "+epochColumns+
			" FROM context_epochs WHERE conversation_id=? AND closed_at IS NULL", scope.id))
		if err != nil {
			return err
		}
		if err := replaceEpoch(ctx, tx, scope.id, e.ID, e.StableThrough, e.StableThrough, "", true, now); err != nil {
			return err
		}
		for _, query := range []string{
			"UPDATE conversations SET generation=generation+1,routing_session_id=NULL WHERE id=?",
			"DELETE FROM session_tickers WHERE conversation_id=?",
			"DELETE FROM ticker_events WHERE conversation_id=?",
			`UPDATE shell_jobs SET state=CASE WHEN state='running' THEN 'interrupted_by_reset' ELSE state END,
				completion_pending=0 WHERE conversation_id=? AND (state='running' OR completion_pending=1)`,
		} {
			if _, err := tx.ExecContext(ctx, query, scope.id); err != nil {
				return err
			}
		}
		return nil
	})
}

func replaceEpoch(ctx context.Context, tx *sql.Tx, conversationID, epochID, covered, stable int64, summary string, safe bool, now time.Time) error {
	if err := changed(tx.ExecContext(ctx, "UPDATE context_epochs SET closed_at=? WHERE id=? AND closed_at IS NULL",
		now.UnixMilli(), epochID)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO context_epochs(conversation_id,base_summary,
		base_summary_memory_safe,base_through_turn_id,owned_after_turn_id,stable_through_turn_id,memorized_through_turn_id)
		VALUES(?,?,?,?,?,?,?)`, conversationID, summary, safe, covered, stable, stable, stable)
	return err
}

func checkBoundary(ctx context.Context, tx *sql.Tx, conversationID, version int64) error {
	if version == 0 {
		return nil
	}
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM turns
		WHERE conversation_id=? AND id=? AND state<>'running')`, conversationID, version).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return ErrConflict
	}
	return nil
}

func calendarDay(day string) (time.Time, error) {
	date, err := time.Parse(time.DateOnly, day)
	if err != nil || date.Format(time.DateOnly) != day || date.Year() < 1 {
		return time.Time{}, fmt.Errorf("invalid calendar day %q", day)
	}
	return date, nil
}

// PrepareDaily records the exact file and version before publishing Markdown.
func (s *Store) PrepareDaily(ctx context.Context, scope Scope, epoch, from, through int64, day string) error {
	if _, err := calendarDay(day); err != nil {
		return err
	}
	return s.dailyAdvance(ctx, scope, epoch, from, through, day, true, false)
}

// ConfirmDaily advances only the prepared version, after its file marker is checked.
func (s *Store) ConfirmDaily(ctx context.Context, scope Scope, epoch, from, through int64, day string) error {
	return s.dailyAdvance(ctx, scope, epoch, from, through, day, false, true)
}

// ClearDaily releases the exact preparation after confirming the file was never published.
func (s *Store) ClearDaily(ctx context.Context, scope Scope, epoch, through int64, day string) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, `UPDATE context_epochs SET pending_daily_day=NULL,pending_daily_through_turn_id=NULL
		WHERE id=? AND conversation_id=? AND pending_daily_day=? AND pending_daily_through_turn_id=?`,
		epoch, scope.id, day, through))
}

func (s *Store) MemorizeNoChange(ctx context.Context, scope Scope, epoch, from, through int64) error {
	return s.dailyAdvance(ctx, scope, epoch, from, through, "", false, false)
}

func (s *Store) dailyAdvance(ctx context.Context, scope Scope, epoch, from, through int64, day string, prepare, confirm bool) error {
	if err := s.check(scope); err != nil {
		return err
	}
	if through <= from {
		return ErrConflict
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := checkBoundary(ctx, tx, scope.id, through); err != nil {
			return err
		}
		const target = " WHERE id=? AND conversation_id=? AND memorized_through_turn_id=? AND stable_through_turn_id>=?"
		switch {
		case prepare:
			return changed(tx.ExecContext(ctx, `UPDATE context_epochs SET pending_daily_day=?,pending_daily_through_turn_id=?`+
				target+" AND pending_daily_day IS NULL", day, through, epoch, scope.id, from, through))
		case confirm:
			return changed(tx.ExecContext(ctx, `UPDATE context_epochs SET memorized_through_turn_id=?,pending_daily_day=NULL,pending_daily_through_turn_id=NULL`+
				target+" AND pending_daily_day=? AND pending_daily_through_turn_id=?", through, epoch, scope.id, from, through, day, through))
		default:
			return changed(tx.ExecContext(ctx, "UPDATE context_epochs SET memorized_through_turn_id=?"+
				target+" AND pending_daily_day IS NULL", through, epoch, scope.id, from, through))
		}
	})
}

// Epoch reads a single authorized epoch, including archived pending work.
func (s *Store) Epoch(ctx context.Context, scope Scope, id int64) (Epoch, error) {
	if err := s.check(scope); err != nil {
		return Epoch{}, err
	}
	epoch, err := scanEpoch(s.db.QueryRowContext(ctx, "SELECT "+epochColumns+
		" FROM context_epochs WHERE conversation_id=? AND id=?", scope.id, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Epoch{}, ErrNotFound
	}
	return epoch, err
}
