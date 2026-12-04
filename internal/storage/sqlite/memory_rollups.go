package sqlite

import (
	"context"
	"fmt"

	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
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
