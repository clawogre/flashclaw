package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"flashclaw/internal/storage/sqlite/db"
)

// ActivateMemoryRollups records the first civil day and Monday used by rollups.
func (s *Store) ActivateMemoryRollups(ctx context.Context, day, week string) (firstDay, firstWeek string, err error) {
	err = s.q.RecordMemoryRollupActivation(ctx, db.RecordMemoryRollupActivationParams{FirstDay: day, FirstWeek: week})
	if err != nil {
		return "", "", fmt.Errorf("record memory rollup activation: %w", err)
	}
	activation, err := s.q.GetMemoryRollupActivation(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read memory rollup activation: %w", err)
	}
	return activation.FirstDay, activation.FirstWeek, nil
}

func (s *Store) MemoryRollupDone(ctx context.Context, kind, source string) (bool, error) {
	done, err := s.q.MemoryRollupDone(ctx, db.MemoryRollupDoneParams{Kind: kind, Source: source})
	if err != nil {
		return false, fmt.Errorf("read memory rollup progress: %w", err)
	}
	return done, nil
}

func (s *Store) CompleteMemoryRollup(ctx context.Context, kind, source string) error {
	err := s.q.CompleteMemoryRollup(ctx, db.CompleteMemoryRollupParams{Kind: kind, Source: source})
	if err != nil {
		return fmt.Errorf("save memory rollup progress: %w", err)
	}
	return nil
}

// ImportMemoryRollups copies progress, including completed NO_CHANGE sources,
// using a single transaction in the destination. Repeating the import is safe.
func (s *Store) ImportMemoryRollups(ctx context.Context, legacy *Store) error {
	activation, err := legacy.q.GetMemoryRollupActivation(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read legacy rollup activation: %w", err)
	}
	sources, err := legacy.q.ListMemoryRollupSources(ctx)
	if err != nil {
		return fmt.Errorf("read legacy rollup progress: %w", err)
	}
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rollup import: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	err = q.MergeMemoryRollupActivation(ctx, db.MergeMemoryRollupActivationParams{
		FirstDay: activation.FirstDay, FirstWeek: activation.FirstWeek,
	})
	if err != nil {
		return fmt.Errorf("import rollup activation: %w", err)
	}
	for _, source := range sources {
		if err := q.CompleteMemoryRollup(ctx, db.CompleteMemoryRollupParams{Kind: source.Kind, Source: source.Source}); err != nil {
			return fmt.Errorf("import rollup source: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit rollup import: %w", err)
	}
	return nil
}
