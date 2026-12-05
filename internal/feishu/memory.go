package feishu

import (
	"context"
	"database/sql"
	"errors"
	"iter"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/memory"
	"flashclaw/internal/storage/sqlite"
)

// History uses the startup-owned writer for turns, recovery and checkpoints.
// Only the workspace worker uses the read connection and discovery cursor.
type History struct {
	writer *sqlite.Store
	cfg    config.Feishu
	logger *zap.Logger

	mu     sync.Mutex
	active map[conversation.Key]bool
	after  int64
}

func NewHistory(writer *sqlite.Store, cfg config.Feishu, logger *zap.Logger) *History {
	cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
	return &History{writer: writer, cfg: cfg, logger: logger, active: make(map[conversation.Key]bool)}
}

func (h *History) authorize(_ context.Context, scope sqlite.FeishuScope) bool {
	return allowsScope(h.cfg, scope)
}

func allowsScope(cfg config.Feishu, scope sqlite.FeishuScope) bool {
	return scope.AppID == cfg.AppID && scope.UserOpenID == cfg.UserOpenID &&
		(scope.ChatKind == "p2p" || scope.ChatKind == "group" && slices.Contains(cfg.GroupChatIDs, scope.ChatID))
}

func (h *History) enter(key conversation.Key) func() {
	h.mu.Lock()
	h.active[key] = true
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.active, key)
		h.mu.Unlock()
	}
}

func (h *History) Pending(reader *sqlite.Store) func(context.Context, int) iter.Seq[memory.EpochJob] {
	return func(ctx context.Context, limit int) iter.Seq[memory.EpochJob] {
		return func(yield func(memory.EpochJob) bool) {
			start := h.after
			wrapped := false
			for limit > 0 && ctx.Err() == nil {
				read, cancel := context.WithTimeout(ctx, time.Second)
				page, err := reader.ListFeishuMappings(read, h.cfg.AppID, h.cfg.UserOpenID, h.after, min(32, limit))
				cancel()
				if err != nil {
					h.logger.Warn("Feishu memory source discovery failed")
					return
				}
				if len(page) == 0 {
					h.after = 0
					if wrapped || start == 0 {
						return
					}
					wrapped = true
					continue
				}
				for _, mapping := range page {
					id := -int64(mapping.Key.ThreadID)
					if ctx.Err() != nil || wrapped && id > start {
						return
					}
					h.after = id
					limit--
					if h.authorize(ctx, mapping.Scope) && !h.visit(ctx, reader, mapping, yield) {
						return
					}
				}
			}
		}
	}
}

func (h *History) visit(ctx context.Context, reader *sqlite.Store, mapping sqlite.FeishuMapping, yield func(memory.EpochJob) bool) bool {
	read, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	writer, err := h.writer.BindFeishuEpochs(read, mapping.Key, mapping.Scope, h.authorize)
	if err != nil {
		h.logger.Warn("Feishu memory writer scope unavailable")
		return true
	}
	source, err := reader.BindFeishuEpochs(read, mapping.Key, mapping.Scope, h.authorize)
	if err != nil {
		h.logger.Warn("Feishu memory reader scope unavailable")
		return true
	}
	identity, after, err := source.MemoryPosition(read)
	if err != nil {
		h.logger.Warn("Feishu memory source position unavailable")
		return true
	}
	writerIdentity, _, err := writer.MemoryPosition(read)
	if err != nil || writerIdentity != identity {
		h.logger.Warn("Feishu memory source identity unavailable")
		return true
	}
	if err := writer.RecoverInterruptedTurns(read, func(recover func() error) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.active[mapping.Key] {
			return nil
		}
		return recover()
	}); err != nil {
		h.logger.Warn("Feishu memory source recovery failed")
		return true
	}
	id, err := source.NextPendingEpoch(read, after)
	if errors.Is(err, sql.ErrNoRows) && after != 0 {
		id, err = source.NextPendingEpoch(read, 0)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err != nil || writer.SetPendingCursor(read, id) != nil {
		h.logger.Warn("Feishu memory epoch discovery failed")
		return true
	}
	cancel()
	return yield(memory.EpochJob{
		SourceID: "main-" + identity, ID: id, Source: source, Advance: writer.Advance,
		DailyCommit: source.DailyCommit, RecordDailyCommit: writer.RecordDailyCommit,
	})
}
