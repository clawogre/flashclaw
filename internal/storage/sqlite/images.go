package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

var _ vision.Catalog = (*Store)(nil)

func (s *Store) RegisterImage(ctx context.Context, record vision.Record) error {
	m, o := record.Stored, record.Original
	return s.q.RegisterImage(ctx, db.RegisterImageParams{
		ID: m.ID(), Sha1: m.SHA1, Suffix: m.Suffix, SizeBytes: m.Size,
		Width: int64(m.Width), Height: int64(m.Height),
		OriginalSha1: o.SHA1, OriginalSuffix: o.Suffix, OriginalSizeBytes: o.Size,
		OriginalWidth: int64(o.Width), OriginalHeight: int64(o.Height),
		CreatedAtNs: record.CreatedAt.UnixNano(),
	})
}

func (s *Store) ImageRecord(ctx context.Context, id string) (vision.Record, error) {
	row, err := s.q.FindImage(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return vision.Record{}, vision.ErrImageNotFound
	}
	if err != nil {
		return vision.Record{}, err
	}
	out := vision.Record{
		Stored:    vision.Metadata{SHA1: row.Sha1, Suffix: row.Suffix, Size: row.SizeBytes, Width: int(row.Width), Height: int(row.Height)},
		Original:  vision.Metadata{SHA1: row.OriginalSha1, Suffix: row.OriginalSuffix, Size: row.OriginalSizeBytes, Width: int(row.OriginalWidth), Height: int(row.OriginalHeight)},
		CreatedAt: time.Unix(0, row.CreatedAtNs).UTC(), UseCount: row.UseCount,
	}
	if row.LastUsedAtNs.Valid {
		out.LastUsedAt = time.Unix(0, row.LastUsedAtNs.Int64).UTC()
	}
	return out, nil
}

func (s *Store) RecordImageUse(ctx context.Context, id string, when time.Time) error {
	n, err := s.q.IncrementImageUse(ctx, db.IncrementImageUseParams{ID: id, UsedAtNs: sql.NullInt64{Int64: when.UnixNano(), Valid: true}})
	if err == nil && n != 1 {
		return vision.ErrImageNotFound
	}
	return err
}
