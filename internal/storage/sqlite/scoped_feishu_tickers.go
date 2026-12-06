package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

const maxFeishuTickerMappingPage = 32

// ScopedFeishuTickers binds timer operations to an existing, append-only
// mapping in this database. The authorizer must check the current app and
// operator and allow private chats and currently allowlisted groups. Claim
// operations can call it within a transaction, so it must check in-memory
// state only and must not access the database.
type ScopedFeishuTickers struct {
	store     *Store
	key       conversation.Key
	scope     FeishuScope
	authorize func(context.Context, FeishuScope) bool
	onClaim   func(int64, []conversation.TickerEvent)
}

// WithClaimObserver returns a turn-local binding that reports the persisted
// turn ID and ordered events after commit. The observer must not block dispatch.
func (s ScopedFeishuTickers) WithClaimObserver(report func(int64, []conversation.TickerEvent)) *ScopedFeishuTickers {
	s.onClaim = report
	return &s
}

func (s *Store) BindFeishuTickers(ctx context.Context, key conversation.Key, scope FeishuScope, authorize func(context.Context, FeishuScope) bool) (*ScopedFeishuTickers, error) {
	timers := &ScopedFeishuTickers{store: s, key: key, scope: scope, authorize: authorize}
	if err := timers.check(ctx, key); err != nil {
		return nil, err
	}
	mapped, err := s.LoadFeishuScope(ctx, key)
	if err != nil {
		return nil, err
	}
	if mapped != scope {
		return nil, errors.New("mapped key does not match the Feishu timer scope")
	}
	return timers, nil
}

func (s *ScopedFeishuTickers) check(ctx context.Context, key conversation.Key) error {
	if key != s.key || !isFeishuConversationKey(key) {
		return errors.New("invalid key for scoped Feishu timers")
	}
	if s.authorize == nil || !s.scope.valid() || !s.authorize(ctx, s.scope) {
		return errors.New("unauthorized Feishu timer scope")
	}
	return ctx.Err()
}

func (s *ScopedFeishuTickers) ListTickers(ctx context.Context, key conversation.Key, now time.Time) ([]conversation.Ticker, error) {
	if err := s.check(ctx, key); err != nil {
		return nil, err
	}
	return s.store.ListTickers(ctx, key, now)
}

func (s *ScopedFeishuTickers) SetTicker(ctx context.Context, key conversation.Key, ticker conversation.Ticker) error {
	if err := s.check(ctx, key); err != nil {
		return err
	}
	return s.store.SetTicker(ctx, key, ticker)
}

// RemoveTicker stops future occurrences and preserves pending and claimed events.
func (s *ScopedFeishuTickers) RemoveTicker(ctx context.Context, key conversation.Key, name string) (bool, error) {
	if err := s.check(ctx, key); err != nil {
		return false, err
	}
	return s.store.RemoveTicker(ctx, key, name)
}

// ResumeTickers applies the Telegram restart policy to this mapping. It skips
// missed deadlines through now and reports whether any already enqueued
// events remain, regardless of whether an announcement was attempted.
func (s *ScopedFeishuTickers) ResumeTickers(ctx context.Context, now time.Time) (bool, error) {
	if err := s.check(ctx, s.key); err != nil {
		return false, err
	}
	nowNs, err := tickerTimestamp(now)
	if err != nil {
		return false, err
	}
	tx, err := s.store.conn.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin Feishu timer recovery: %w", err)
	}
	defer tx.Rollback()
	q := s.store.q.WithTx(tx)
	thread := int64(s.key.ThreadID)
	if err := q.DeleteExpiredFeishuTickers(ctx, db.DeleteExpiredFeishuTickersParams{
		ThreadID: thread, Now: sql.NullInt64{Int64: nowNs, Valid: true},
	}); err != nil {
		return false, fmt.Errorf("prune expired Feishu timers: %w", err)
	}
	overdue, err := q.ListOverdueFeishuTickers(ctx, db.ListOverdueFeishuTickersParams{ThreadID: thread, Now: nowNs})
	if err != nil {
		return false, fmt.Errorf("list missed Feishu timer deadlines: %w", err)
	}
	if err := skipMissedTickerDeadlines(ctx, q, overdue, nowNs); err != nil {
		return false, err
	}
	if err := q.DeleteExhaustedFeishuTickers(ctx, thread); err != nil {
		return false, fmt.Errorf("prune exhausted Feishu timers: %w", err)
	}
	pending, err := hasPendingTickerEvents(ctx, q, s.key)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit Feishu timer recovery: %w", err)
	}
	return pending, nil
}

func (s *ScopedFeishuTickers) FireTickers(ctx context.Context, now time.Time, limit int) (int, error) {
	if err := s.check(ctx, s.key); err != nil {
		return 0, err
	}
	nowNs, err := tickerTimestamp(now)
	if err != nil {
		return 0, err
	}
	if limit <= 0 {
		return 0, errors.New("positive timer firing limit required")
	}
	tx, err := s.store.conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin Feishu timer firing: %w", err)
	}
	defer tx.Rollback()
	q := s.store.q.WithTx(tx)
	thread := int64(s.key.ThreadID)
	fired, err := fireTickerTopics(ctx, q, s.key.ChatID, []int64{thread}, nowNs, limit)
	if err != nil || fired == 0 {
		return 0, err
	}
	if err := q.DeleteExhaustedFeishuTickers(ctx, thread); err != nil {
		return 0, fmt.Errorf("prune exhausted Feishu timers: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit Feishu timer firing: %w", err)
	}
	return fired, nil
}

func (s *ScopedFeishuTickers) HasPendingTickerEvents(ctx context.Context, key conversation.Key) (bool, error) {
	if err := s.check(ctx, key); err != nil {
		return false, err
	}
	return s.store.HasPendingTickerEvents(ctx, key)
}

func (s *ScopedFeishuTickers) AnnounceTickerEvents(ctx context.Context, key conversation.Key, limit int) ([]conversation.TickerEvent, error) {
	if err := s.check(ctx, key); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, errors.New("positive timer announcement limit required")
	}
	return s.store.AnnounceTickerEvents(ctx, key, limit)
}

func (s *ScopedFeishuTickers) TakeTickerEvents(ctx context.Context, key conversation.Key, limit int) ([]conversation.TickerEvent, error) {
	if err := s.check(ctx, key); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, errors.New("positive timer claim limit required")
	}
	return s.store.TakeTickerEvents(ctx, key, limit)
}

// ClaimTurnInputs claims pending events and appends their Feishu envelope to
// the bound mapping's unfinished turn. It returns the envelope after commit,
// or an empty string if there were no events or the transaction failed.
func (s *ScopedFeishuTickers) ClaimTurnInputs(ctx context.Context, key conversation.Key, turnID int64, limit int) (string, error) {
	if err := s.check(ctx, key); err != nil {
		return "", err
	}
	if turnID <= 0 {
		return "", errors.New("positive Feishu timer turn ID required")
	}
	if err := checkFeishuTickerClaimLimit(limit); err != nil {
		return "", err
	}
	tx, err := s.store.conn.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin Feishu timer input claim: %w", err)
	}
	defer tx.Rollback()
	q := s.store.q.WithTx(tx)
	events, err := takeTickerEvents(ctx, q, key, limit)
	if err != nil {
		return "", err
	}
	if len(events) == 0 {
		return "", ctx.Err()
	}
	if err := checkFeishuTickerTurn(ctx, q, key, turnID); err != nil {
		return "", err
	}
	batch := conversation.FeishuTickerInput(events)
	if err := addTurnInputs(ctx, q, key, turnID, batch); err != nil {
		return "", err
	}
	if err := s.check(ctx, key); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit Feishu timer input claim: %w", err)
	}
	if s.onClaim != nil {
		s.onClaim(turnID, events)
	}
	return batch, nil
}

// PrepareTickerTurn snapshots the pending head without consuming it. The
// dispatch callback compares the exact batch inside the claim transaction.
func (s *ScopedFeishuTickers) PrepareTickerTurn(ctx context.Context, key conversation.Key, limit int) (string, func(context.Context) (int64, error), error) {
	if err := s.check(ctx, key); err != nil {
		return "", nil, err
	}
	if err := checkFeishuTickerClaimLimit(limit); err != nil {
		return "", nil, err
	}
	rows, err := s.store.q.PeekTickerEvents(ctx, db.PeekTickerEventsParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), EventLimit: int64(limit)})
	if err != nil {
		return "", nil, fmt.Errorf("prepare timer events: %w", err)
	}
	if len(rows) == 0 {
		return "", nil, ctx.Err()
	}
	events := tickerEvents(rows)
	batch := conversation.FeishuTickerInput(events)
	return batch, func(ctx context.Context) (int64, error) {
		return s.commitTickerTurn(ctx, key, events, batch)
	}, nil
}

func (s *ScopedFeishuTickers) commitTickerTurn(ctx context.Context, key conversation.Key, prepared []conversation.TickerEvent, batch string) (int64, error) {
	// Bind already checked the append-only mapping. Recheck current in-memory
	// authorization before touching the writer and again inside the transaction.
	if err := s.check(ctx, key); err != nil {
		return 0, err
	}
	tx, err := s.store.conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin Feishu timer turn claim: %w", err)
	}
	defer tx.Rollback()
	q := s.store.q.WithTx(tx)
	events, err := takeTickerEvents(ctx, q, key, len(prepared))
	if err != nil {
		return 0, err
	}
	if !slices.Equal(events, prepared) {
		return 0, errors.New("prepared Feishu timer batch changed")
	}
	params := db.BeginTurnParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), UserText: batch, ImageIds: "[]"}
	var id int64
	if s.store.tracksEpochs(key) {
		id, err = insertEpochTurn(ctx, q, key, params, "")
	} else {
		id, err = insertUntrackedTurn(ctx, q, params, true)
	}
	if err != nil {
		return 0, err
	}
	if err := s.check(ctx, key); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit Feishu timer turn claim: %w", err)
	}
	if s.onClaim != nil {
		s.onClaim(id, events)
	}
	return id, nil
}

func checkFeishuTickerClaimLimit(limit int) error {
	if limit <= 0 || limit > maxPendingTickerEvents {
		return fmt.Errorf("claim limit for Feishu timers must be between 1 and %d", maxPendingTickerEvents)
	}
	return nil
}

func checkFeishuTickerTurn(ctx context.Context, q *db.Queries, key conversation.Key, id int64) error {
	rows, err := q.ListNewestTurns(ctx, db.ListNewestTurnsParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), AfterID: id - 1, ThroughID: id, TurnLimit: 1,
	})
	if err != nil {
		return fmt.Errorf("read Feishu timer turn: %w", err)
	}
	if len(rows) != 1 {
		return errors.New("no Feishu timer turn with that ID in the bound mapping")
	}
	turn, err := decodeStoredTurn(db.ListOldestTurnsRow(rows[0]))
	if err != nil {
		return fmt.Errorf("decode Feishu timer turn: %w", err)
	}
	// A successful terminal tool result can finish a turn with no assistant text.
	turns := []conversation.StoredTurn{turn}
	if err := attachToolRounds(ctx, q, key, turns); err != nil {
		return fmt.Errorf("read Feishu timer turn tool rounds: %w", err)
	}
	if !turns[0].Unfinished() {
		return errors.New("cannot claim inputs for an already completed Feishu timer turn")
	}
	return nil
}

// ListFeishuTickerCandidates checks one page of existing mappings for the given
// app and operator. Only currently authorized mappings are checked for due
// schedules or pending events. The cursor advances across inactive and denied
// mappings too, so callers must continue even when a page has no candidates.
// A zero next cursor ends the sweep. Start the next sweep at zero.
// Candidates are read-only hints and must be bound before use.
func (s *Store) ListFeishuTickerCandidates(ctx context.Context, app, operator string, after int64, limit int, now time.Time, authorize func(context.Context, FeishuScope) bool) ([]FeishuMapping, int64, error) {
	if !feishuScopeAppID.MatchString(app) || !feishuScopeUserID.MatchString(operator) || authorize == nil {
		return nil, after, errors.New("valid Feishu timer actor and authorizer required")
	}
	if after < 0 || limit <= 0 {
		return nil, after, errors.New("nonnegative Feishu timer cursor and positive page size required")
	}
	nowNs, err := tickerTimestamp(now)
	if err != nil {
		return nil, after, err
	}
	limit = min(limit, maxFeishuTickerMappingPage)
	page, err := s.ListFeishuMappings(ctx, app, operator, after, limit)
	if err != nil {
		return nil, after, err
	}
	var next int64
	if len(page) == limit {
		next = -int64(page[len(page)-1].Key.ThreadID)
	}
	var candidates []FeishuMapping
	for _, mapping := range page {
		if err := ctx.Err(); err != nil {
			return nil, after, err
		}
		if !mapping.Scope.valid() || !authorize(ctx, mapping.Scope) {
			continue
		}
		pending, err := s.HasPendingTickerEvents(ctx, mapping.Key)
		if err != nil {
			return nil, after, err
		}
		if !pending {
			_, err := nextDueTicker(ctx, s.q, mapping.Key.ChatID, int64(mapping.Key.ThreadID), nowNs)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, after, fmt.Errorf("check due Feishu timers: %w", err)
			}
		}
		candidates = append(candidates, mapping)
	}
	return candidates, next, nil
}
