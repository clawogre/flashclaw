package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
	"flashclaw/internal/vision"
)

// FeishuImageCatalog binds private image metadata to an existing conversation.
// The transport must authorize the source before asking for this catalog.
func (s *Store) FeishuImageCatalog(ctx context.Context, key conversation.Key, scope FeishuScope) (vision.Catalog, string, error) {
	mapped, err := s.LoadFeishuScope(ctx, key)
	if err != nil {
		return nil, "", err
	}
	if mapped != scope || mapped.ChatKind != "p2p" {
		return nil, "", errors.New("invalid private Feishu image scope")
	}
	identity, _, err := s.feishuMemoryPosition(ctx, key)
	if err != nil {
		return nil, "", err
	}
	return feishuImageCatalog{s.q, -int64(key.ThreadID)}, identity, nil
}

type feishuImageCatalog struct {
	q       *db.Queries
	scopeID int64
}

func (s feishuImageCatalog) RegisterImage(ctx context.Context, record vision.Record) error {
	m, o := record.Stored, record.Original
	return s.q.RegisterScopedFeishuImage(ctx, db.RegisterScopedFeishuImageParams{
		ScopeID: s.scopeID,
		ID:      m.ID(), Sha1: m.SHA1, Suffix: m.Suffix, SizeBytes: m.Size,
		Width: int64(m.Width), Height: int64(m.Height),
		OriginalSha1: o.SHA1, OriginalSuffix: o.Suffix, OriginalSizeBytes: o.Size,
		OriginalWidth: int64(o.Width), OriginalHeight: int64(o.Height),
		CreatedAtNs: record.CreatedAt.UnixNano(),
	})
}

func (s feishuImageCatalog) ImageRecord(ctx context.Context, id string) (vision.Record, error) {
	row, err := s.q.FindScopedFeishuImage(ctx, db.FindScopedFeishuImageParams{ScopeID: s.scopeID, ID: id})
	if errors.Is(err, sql.ErrNoRows) {
		return vision.Record{}, vision.ErrImageNotFound
	}
	if err != nil {
		return vision.Record{}, err
	}
	record := vision.Record{
		Stored:    vision.Metadata{SHA1: row.Sha1, Suffix: row.Suffix, Size: row.SizeBytes, Width: int(row.Width), Height: int(row.Height)},
		Original:  vision.Metadata{SHA1: row.OriginalSha1, Suffix: row.OriginalSuffix, Size: row.OriginalSizeBytes, Width: int(row.OriginalWidth), Height: int(row.OriginalHeight)},
		CreatedAt: time.Unix(0, row.CreatedAtNs).UTC(), UseCount: row.UseCount,
	}
	if row.LastUsedAtNs.Valid {
		record.LastUsedAt = time.Unix(0, row.LastUsedAtNs.Int64).UTC()
	}
	return record, nil
}

func (s feishuImageCatalog) RecordImageUse(ctx context.Context, id string, when time.Time) error {
	n, err := s.q.IncrementScopedFeishuImageUse(ctx, db.IncrementScopedFeishuImageUseParams{
		ScopeID: s.scopeID, ID: id, UsedAtNs: sql.NullInt64{Int64: when.UnixNano(), Valid: true},
	})
	if err == nil && n != 1 {
		return vision.ErrImageNotFound
	}
	return err
}
