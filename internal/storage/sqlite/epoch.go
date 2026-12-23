package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/db"
)

type Epoch struct {
	ID, BaseThrough, OwnedAfter, StableThrough, MemorizedThrough int64
	Summary                                                      string
	MemorySafe                                                   bool
	ClosedAt                                                     *int64
	PendingDay                                                   *string
	PendingThrough                                               *int64
}

func epochFromRow(row db.ContextEpoch) Epoch {
	return Epoch{
		ID: row.ID, BaseThrough: row.BaseThroughTurnID, OwnedAfter: row.OwnedAfterTurnID,
		StableThrough: row.StableThroughTurnID, MemorizedThrough: row.MemorizedThroughTurnID,
		Summary: row.BaseSummary, MemorySafe: row.BaseSummaryMemorySafe != 0, ClosedAt: int64Pointer(row.ClosedAt),
		PendingDay: stringPointer(row.PendingDailyDay), PendingThrough: int64Pointer(row.PendingDailyThroughTurnID),
	}
}

func (s *Store) ActiveEpoch(ctx context.Context, scope Scope) (Epoch, error) {
	if err := s.check(scope); err != nil {
		return Epoch{}, err
	}
	row, err := s.queries.GetActiveEpoch(ctx, scope.id)
	return epochFromRow(row), err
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
	rows, err := s.queries.ListPendingEpochs(ctx, db.ListPendingEpochsParams{
		ConversationID: scope.id, AfterID: after, Prepared: sqliteBool(prepared), PageSize: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	var epochs []Epoch
	for _, row := range rows {
		epochs = append(epochs, epochFromRow(row))
	}
	return epochs, nil
}

func (s *Store) Compact(ctx context.Context, scope Scope, epochID, stable, covered int64, summary string, memorySafe bool, now time.Time) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return s.write(ctx, func(q *db.Queries) error {
		row, err := q.GetActiveEpoch(ctx, scope.id)
		if err != nil {
			return err
		}
		e := epochFromRow(row)
		if e.ID != epochID || e.StableThrough != stable || covered < e.BaseThrough || covered > stable {
			return ErrConflict
		}
		if err := checkBoundary(ctx, q, scope.id, covered); err != nil {
			return err
		}
		excluded, err := q.HasExcludedTurns(ctx, db.HasExcludedTurnsParams{
			ConversationID: scope.id, AfterID: e.BaseThrough, ThroughID: covered,
		})
		if err != nil {
			return err
		}
		return replaceEpoch(ctx, q, scope.id, e.ID, covered, stable, summary, memorySafe && e.MemorySafe && excluded == 0, now)
	})
}

// Reset archives the active context and invalidates work from the previous generation.
func (s *Store) Reset(ctx context.Context, scope Scope, now time.Time) error {
	return s.reset(ctx, scope, now, nil)
}

func (s *Store) reset(ctx context.Context, scope Scope, now time.Time, incognito *db.StartIncognitoParams) error {
	if err := s.check(scope); err != nil {
		return err
	}
	var finishedTurn, archivedEpoch, through, generation, tickers, events int64
	var runningJobs, pendingExits int
	var clearedSession bool
	stage := "begin_transaction"
	err := s.write(ctx, func(q *db.Queries) error {
		var err error
		if incognito != nil && incognito.RequestID != 0 {
			stage = "check_incognito_receipt"
			_, err := q.PendingIncognitoReset(ctx, db.PendingIncognitoResetParams{ConversationID: scope.id, ID: incognito.RequestID})
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConflict // A newer reset invalidated this request.
			}
			if err != nil {
				return err
			}
			previous, err := q.GetIncognito(ctx, scope.id)
			if err == nil && previous.RequestID == incognito.RequestID {
				stage = "incognito_already_reset"
				return nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		stage = "finish_running_turn"
		if finishedTurn, err = finishRunning(ctx, q, scope.id, now); err != nil {
			return err
		}
		stage = "archive_context"
		row, err := q.GetActiveEpoch(ctx, scope.id)
		if err != nil {
			return err
		}
		archivedEpoch, through = row.ID, row.StableThroughTurnID
		if err := replaceEpoch(ctx, q, scope.id, archivedEpoch, through, through, "", true, now); err != nil {
			return err
		}
		stage = "reset_generation"
		previousSession, err := q.GetSessionID(ctx, scope.id)
		if err != nil {
			return err
		}
		clearedSession = previousSession.Valid
		if generation, err = q.ResetConversation(ctx, scope.id); err != nil {
			return err
		}
		stage = "reset_incognito"
		if err := q.ClearIncognito(ctx, scope.id); err != nil {
			return err
		}
		if incognito != nil {
			if err := q.StartIncognito(ctx, *incognito); err != nil {
				return err
			}
		}
		stage = "delete_tickers"
		if tickers, err = q.DeleteConversationTickers(ctx, scope.id); err != nil {
			return err
		}
		stage = "delete_ticker_events"
		if events, err = q.DeleteConversationTickerEvents(ctx, scope.id); err != nil {
			return err
		}
		stage = "reset_shell_jobs"
		states, err := q.ResetJobs(ctx, scope.id)
		if err != nil {
			return err
		}
		// Running and pending exit are disjoint by the shell_jobs constraints.
		// Every returned row is either newly marked interrupted or an exited job
		// whose pending completion was cleared.
		for _, state := range states {
			if state == "interrupted_by_reset" {
				runningJobs++
			} else {
				pendingExits++
			}
		}
		stage = "commit"
		return nil
	})
	if err == nil && stage == "incognito_already_reset" {
		return nil
	}
	fields := []zap.Field{zap.Int64("conversation_id", scope.id)}
	if err != nil {
		outcome := "failed"
		if stage == "commit" {
			outcome = "commit_unconfirmed"
		}
		servicelog.Debug(ctx, "conversation reset", append(fields, zap.String("outcome", outcome), zap.String("stage", stage), zap.Error(err))...)
		return err
	}
	servicelog.Debug(ctx, "conversation reset", append(fields, zap.String("outcome", "committed"),
		zap.Int64("previous_generation", generation-1), zap.Int64("generation", generation),
		zap.Int64("archived_epoch_id", archivedEpoch), zap.Int64("through_turn_id", through),
		zap.Int64("finished_running_turn_id", finishedTurn), zap.Bool("cleared_session_id", clearedSession),
		zap.Int64("deleted_tickers", tickers), zap.Int64("deleted_ticker_events", events),
		zap.Int("interrupted_shell_jobs", runningJobs), zap.Int("cleared_shell_completions", pendingExits))...)
	return nil
}

func replaceEpoch(ctx context.Context, q *db.Queries, conversationID, epochID, covered, stable int64, summary string, safe bool, now time.Time) error {
	if err := changed(q.CloseEpoch(ctx, db.CloseEpochParams{
		ClosedAt: sql.NullInt64{Int64: now.UnixMilli(), Valid: true}, EpochID: epochID,
	})); err != nil {
		return err
	}
	return q.InsertEpoch(ctx, db.InsertEpochParams{
		ConversationID: conversationID, BaseSummary: summary, BaseSummaryMemorySafe: sqliteBool(safe),
		BaseThroughTurnID: covered, StableThroughTurnID: stable,
	})
}

func checkBoundary(ctx context.Context, q *db.Queries, conversationID, version int64) error {
	if version == 0 {
		return nil
	}
	exists, err := q.IsFinishedTurn(ctx, db.IsFinishedTurnParams{ConversationID: conversationID, TurnID: version})
	if err != nil {
		return err
	}
	if exists == 0 {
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
	return changed(s.queries.ClearDaily(ctx, db.ClearDailyParams{
		EpochID: epoch, ConversationID: scope.id, Day: sql.NullString{String: day, Valid: true},
		ThroughID: sql.NullInt64{Int64: through, Valid: true},
	}))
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
	return s.write(ctx, func(q *db.Queries) error {
		if err := checkBoundary(ctx, q, scope.id, through); err != nil {
			return err
		}
		switch {
		case prepare:
			return changed(q.PrepareDaily(ctx, db.PrepareDailyParams{
				EpochID: epoch, ConversationID: scope.id, FromID: from,
				Day: sql.NullString{String: day, Valid: true}, ThroughID: sql.NullInt64{Int64: through, Valid: true},
			}))
		case confirm:
			return changed(q.ConfirmDaily(ctx, db.ConfirmDailyParams{
				EpochID: epoch, ConversationID: scope.id, FromID: from, ThroughID: through,
				Day: sql.NullString{String: day, Valid: true},
			}))
		default:
			return changed(q.MemorizeNoChange(ctx, db.MemorizeNoChangeParams{
				EpochID: epoch, ConversationID: scope.id, FromID: from, ThroughID: through,
			}))
		}
	})
}

// Epoch reads a single authorized epoch, including archived pending work.
func (s *Store) Epoch(ctx context.Context, scope Scope, id int64) (Epoch, error) {
	if err := s.check(scope); err != nil {
		return Epoch{}, err
	}
	row, err := s.queries.GetEpoch(ctx, db.GetEpochParams{ConversationID: scope.id, EpochID: id})
	if errors.Is(err, sql.ErrNoRows) {
		return Epoch{}, ErrNotFound
	}
	return epochFromRow(row), err
}
