package sqlite

import (
	"context"
	"database/sql"
	"time"

	"flashclaw/internal/storage/sqlite/db"
	"go.uber.org/zap"
)

// EraseObsoleteToolCalls keeps only a traversal position between transactions,
// never an eligibility decision. Start over after errors or a process restart.
func (s *Store) EraseObsoleteToolCalls(ctx context.Context) (int64, error) {
	var after db.ToolErasurePageParams
	var total int64
	for {
		var next db.ToolErasurePageParams
		var count int64
		err := s.write(ctx, func(q *db.Queries) error {
			rows, err := q.ToolErasurePage(ctx, after)
			if err != nil || len(rows) == 0 {
				return err
			}
			last := rows[len(rows)-1]
			next = db.ToolErasurePageParams{AfterTurn: last.TurnID, AfterStep: last.StepSeq, AfterPosition: last.Position}
			count, err = q.EraseToolPage(ctx, db.EraseToolPageParams{AfterTurn: after.AfterTurn, AfterStep: after.AfterStep, AfterPosition: after.AfterPosition, LastTurn: last.TurnID, LastStep: last.StepSeq, LastPosition: last.Position, ErasedAt: sql.NullInt64{Int64: time.Now().UnixMilli(), Valid: true}})
			return err
		})
		if err != nil {
			return total, err
		}
		if next.AfterTurn == 0 {
			return total, nil
		}
		total += count
		after = next
	}
}

// StartToolErasure is independent of memory-worker availability. The returned
// function stops the worker and waits before the owning store is closed.
func (s *Store) StartToolErasure(parent context.Context, log *zap.Logger) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				count, err := s.EraseObsoleteToolCalls(ctx)
				if err != nil && ctx.Err() == nil {
					log.Warn("Tool call erasure interrupted", zap.Int64("erased_calls", count), zap.Error(err))
				} else if count > 0 {
					log.Info("Tool call erasure committed", zap.Int64("erased_calls", count))
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}
