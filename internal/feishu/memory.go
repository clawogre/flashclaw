package feishu

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/memory"
	"flashclaw/internal/storage/sqlite"
)

// MemorySources discovers only histories registered by accepted Feishu turns.
type MemorySources struct {
	state   string
	scope   string
	groups  map[string]bool
	catalog *sqlite.Store
	logger  *zap.Logger

	mu     sync.Mutex
	active map[string]bool

	// Only the workspace worker visits the catalog.
	after string
}

func digest(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

func OpenMemorySources(ctx context.Context, state string, cfg config.Feishu, logger *zap.Logger) (*MemorySources, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	state, err := prepareHistory(state, cfg)
	if err != nil {
		return nil, err
	}
	scope := memoryScope(cfg)
	catalog, err := sqlite.Open(ctx, memoryCatalogPath(state, scope))
	if err != nil {
		return nil, err
	}
	groups := make(map[string]bool, len(cfg.GroupChatIDs))
	for _, chat := range cfg.GroupChatIDs {
		groups[digest(chat)] = true
	}
	return &MemorySources{
		state: state, scope: scope, groups: groups, catalog: catalog, logger: logger,
		active: make(map[string]bool),
	}, nil
}

func memoryScope(cfg config.Feishu) string {
	return cfg.AppID + "\x00" + cfg.UserOpenID + "\x00"
}

var errUnsafeMemorySource = errors.New("unverified Feishu history source")

func memoryCatalogPath(state, scope string) string {
	return filepath.Join(state, "memory-sources-"+digest(scope)+".sqlite3")
}

func localMemorySource(ctx context.Context, scope, chat string, group bool, history *sqlite.Store) (sqlite.FeishuMemorySource, error) {
	local, err := history.FeishuMemorySource(ctx, digest(scope+chat))
	if errors.Is(err, sql.ErrNoRows) {
		return sqlite.FeishuMemorySource{}, nil
	}
	if err != nil || local.Group != group || !validDigest(local.Identity) {
		return sqlite.FeishuMemorySource{}, errUnsafeMemorySource
	}
	return local, nil
}

func checkCatalogSource(ctx context.Context, catalog *sqlite.Store, chat string, local sqlite.FeishuMemorySource) error {
	registered, err := catalog.FeishuMemorySource(ctx, chat)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		if local.Identity != "" {
			return nil // The existing local binding still authorizes history-only service.
		}
		return errUnsafeMemorySource
	}
	if !sameMemorySource(local, registered) {
		return errUnsafeMemorySource
	}
	return nil
}

func sameMemorySource(local, registered sqlite.FeishuMemorySource) bool {
	return validDigest(registered.Identity) && local.Identity == registered.Identity && local.Group == registered.Group
}

func (b bot) checkHistoryOnlySource(ctx context.Context, in incoming, history *sqlite.Store) error {
	scope, chat := memoryScope(b.cfg), digest(in.chat)
	local, err := localMemorySource(ctx, scope, chat, in.group, history)
	if err != nil {
		return err
	}
	path := memoryCatalogPath(b.state, scope)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errUnsafeMemorySource
	}
	catalog, err := sqlite.OpenEpochReader(ctx, path)
	if err != nil {
		if local.Identity != "" {
			return nil
		}
		return errUnsafeMemorySource
	}
	defer catalog.Close()
	return checkCatalogSource(ctx, catalog, chat, local)
}

func (s *MemorySources) Close() error { return s.catalog.Close() }

func (s *MemorySources) enter(chat string) func() {
	key := digest(chat)
	s.mu.Lock()
	s.active[key] = true
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.active, key)
		s.mu.Unlock()
	}
}

func (s *MemorySources) enable(ctx context.Context, in incoming, history *sqlite.Store) error {
	chat := digest(in.chat)
	if in.group && !s.groups[chat] {
		return errUnsafeMemorySource
	}
	local, err := localMemorySource(ctx, s.scope, chat, in.group, history)
	if err != nil {
		return err
	}
	registered, err := s.catalog.FeishuMemorySource(ctx, chat)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if local.Identity == "" {
			var identity [sha256.Size]byte
			rand.Read(identity[:])
			local, err = history.RegisterFeishuMemorySource(ctx, sqlite.FeishuMemorySource{
				ChatDigest: digest(s.scope + chat), Identity: hex.EncodeToString(identity[:]), Group: in.group,
			})
			if err != nil {
				return err
			}
			if local.Group != in.group || !validDigest(local.Identity) {
				return errUnsafeMemorySource
			}
		}
		registered, err = s.catalog.RegisterFeishuMemorySource(ctx, sqlite.FeishuMemorySource{
			ChatDigest: chat, Identity: local.Identity, Group: local.Group,
		})
		if err != nil {
			return err
		}
	case err != nil:
		if local.Identity == "" {
			return errUnsafeMemorySource
		}
		return err
	}
	if !sameMemorySource(local, registered) {
		return errUnsafeMemorySource
	}
	// The catalog is durable before the first epoch can be created.
	return history.EnableEpochs(ctx, func(int64) {})
}

func validDigest(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (s *MemorySources) verify(ctx context.Context, store *sqlite.Store, source sqlite.FeishuMemorySource) error {
	local, err := store.FeishuMemorySource(ctx, digest(s.scope+source.ChatDigest))
	if err != nil {
		return err
	}
	if !sameMemorySource(local, source) {
		return errUnsafeMemorySource
	}
	return nil
}

// Pending visits each eligible source at most once per sweep and advances the
// catalog cursor before extraction so one failed epoch cannot block newer work.
func (s *MemorySources) Pending(ctx context.Context, limit int) iter.Seq[memory.EpochJob] {
	return func(yield func(memory.EpochJob) bool) {
		start := s.after
		wrapped := false
		for limit > 0 && ctx.Err() == nil {
			read, cancel := context.WithTimeout(ctx, time.Second)
			page, err := s.catalog.FeishuMemorySources(read, s.after, int64(min(32, limit)))
			cancel()
			if err != nil {
				s.logger.Warn("Feishu memory source discovery failed")
				return
			}
			if len(page) == 0 {
				s.after = ""
				if wrapped || start == "" {
					return
				}
				wrapped = true
				continue
			}
			for _, source := range page {
				if ctx.Err() != nil || wrapped && source.ChatDigest > start {
					return
				}
				s.after = source.ChatDigest
				limit--
				if !validDigest(source.ChatDigest) || source.Group && !s.groups[source.ChatDigest] {
					continue
				}
				if !s.visit(ctx, source, yield) {
					return
				}
			}
		}
	}
}

func (s *MemorySources) visit(ctx context.Context, source sqlite.FeishuMemorySource, yield func(memory.EpochJob) bool) bool {
	read, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	path := filepath.Join(s.state, source.ChatDigest+".sqlite3")
	writer, err := sqlite.OpenExistingEpochWriter(read, path)
	if err != nil {
		s.logger.Warn("Feishu memory source unavailable")
		return true
	}
	defer writer.Close()
	if err := s.verify(read, writer, source); err != nil {
		s.logger.Warn("Feishu memory source identity unavailable")
		return true
	}

	// Recovery must never promote an input that a live turn can still modify.
	s.mu.Lock()
	if !s.active[source.ChatDigest] {
		err = writer.RecoverMemoryEpochs(read)
	}
	s.mu.Unlock()
	if err != nil {
		s.logger.Warn("Feishu memory source recovery failed")
		return true
	}
	reader, err := sqlite.OpenEpochReader(read, path)
	if err != nil {
		s.logger.Warn("Feishu memory reader unavailable")
		return true
	}
	defer reader.Close()
	if err := s.verify(read, reader, source); err != nil {
		s.logger.Warn("Feishu memory reader identity unavailable")
		return true
	}
	id, err := reader.NextFeishuMemoryEpoch(read, source.LastEpoch)
	if errors.Is(err, sql.ErrNoRows) && source.LastEpoch != 0 {
		id, err = reader.NextFeishuMemoryEpoch(read, 0)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err != nil || s.catalog.SetFeishuMemoryCursor(read, source, id) != nil {
		s.logger.Warn("Feishu memory epoch discovery failed")
		return true
	}
	cancel()
	return yield(memory.EpochJob{
		SourceID: source.Identity, ID: id, Source: sqlite.FeishuEpochReader{Store: reader},
		Advance: writer.AdvanceFeishuEpochMemory, DailyCommit: reader.FeishuDailyCommit,
		RecordDailyCommit: writer.RecordFeishuDailyCommit,
	})
}
