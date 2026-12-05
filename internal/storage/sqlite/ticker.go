package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

var _ conversation.TickerStore = (*Store)(nil)

const maxPendingTickerEvents = 256

// PruneGroupTickers runs before recovery. One database belongs to one
// FlashClaw instance, so its allowlist governs every negative timer chat ID.
func (s *Store) PruneGroupTickers(ctx context.Context, allowedChatIDs []int64) error {
	if allowedChatIDs == nil {
		allowedChatIDs = []int64{}
	}
	allowed, err := json.Marshal(allowedChatIDs)
	if err != nil {
		return fmt.Errorf("encode allowed Telegram chat IDs: %w", err)
	}
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin removed group timer cleanup: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	if err := q.PruneGroupTickers(ctx, string(allowed)); err != nil {
		return fmt.Errorf("delete removed group timer schedules: %w", err)
	}
	if err := q.PruneGroupTickerEvents(ctx, string(allowed)); err != nil {
		return fmt.Errorf("delete removed group timer events: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit removed group timer cleanup: %w", err)
	}
	return nil
}

func (s *Store) ListTickers(ctx context.Context, key conversation.Key, now time.Time) ([]conversation.Ticker, error) {
	nowNs, err := tickerTimestamp(now)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.ListTickers(ctx, db.ListTickersParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), Now: sql.NullInt64{Int64: nowNs, Valid: true}})
	if err != nil {
		return nil, fmt.Errorf("list timers: %w", err)
	}
	tickers := make([]conversation.Ticker, 0, len(rows))
	for _, row := range rows {
		ticker := conversation.Ticker{
			Name: row.Name, Description: row.Description, IntervalMinutes: int(time.Duration(row.IntervalNs) / time.Minute),
			NextAt: time.Unix(0, row.NextAt).UTC(),
		}
		if row.ExpiresAt.Valid {
			expiresAt := time.Unix(0, row.ExpiresAt.Int64).UTC()
			ticker.ExpiresAt = &expiresAt
		}
		tickers = append(tickers, ticker)
	}
	return tickers, nil
}

func (s *Store) SetTicker(ctx context.Context, key conversation.Key, ticker conversation.Ticker) error {
	nextAt, err := tickerTimestamp(ticker.NextAt)
	if err != nil {
		return err
	}
	var expiresAt sql.NullInt64
	if ticker.ExpiresAt != nil {
		expiry, err := tickerTimestamp(*ticker.ExpiresAt)
		if err != nil {
			return err
		}
		expiresAt = sql.NullInt64{Int64: expiry, Valid: true}
	}
	if ticker.IntervalMinutes <= 0 || int64(ticker.IntervalMinutes) > math.MaxInt64/int64(time.Minute) {
		return fmt.Errorf("timer interval is outside the supported duration range")
	}
	n, err := s.q.SetTicker(ctx, db.SetTickerParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), Name: ticker.Name, Description: ticker.Description,
		IntervalNs: int64(time.Duration(ticker.IntervalMinutes) * time.Minute), ExpiresAt: expiresAt,
		NextAt: nextAt, MaxTickers: conversation.MaxTickers,
	})
	if err != nil {
		return fmt.Errorf("save timer: %w", err)
	}
	if n == 0 {
		return conversation.ErrTickerLimit
	}
	return nil
}

// RemoveTicker deletes the schedule. Pending events remain claimable, and
// events already claimed by a caller are unaffected.
func (s *Store) RemoveTicker(ctx context.Context, key conversation.Key, name string) (bool, error) {
	n, err := s.q.RemoveTicker(ctx, db.RemoveTickerParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), Name: name})
	if err != nil {
		return false, fmt.Errorf("remove timer: %w", err)
	}
	return n != 0, nil
}

// ResumeTickers skips deadlines at or before restart and preserves already
// enqueued events, including events whose announcements were attempted.
func (s *Store) ResumeTickers(ctx context.Context, chatID int64, now time.Time, limit int) ([]int, error) {
	nowNs, err := tickerTimestamp(now)
	if err != nil {
		return nil, err
	}
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin timer recovery: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	if err := q.DeleteExpiredTickers(ctx, db.DeleteExpiredTickersParams{ChatID: chatID, Now: sql.NullInt64{Int64: nowNs, Valid: true}}); err != nil {
		return nil, fmt.Errorf("prune expired timers: %w", err)
	}
	overdue, err := q.ListOverdueTickers(ctx, db.ListOverdueTickersParams{ChatID: chatID, Now: nowNs})
	if err != nil {
		return nil, fmt.Errorf("list missed timer deadlines: %w", err)
	}
	if err := skipMissedTickerDeadlines(ctx, q, overdue, nowNs); err != nil {
		return nil, err
	}
	if err := q.DeleteExhaustedTickers(ctx, chatID); err != nil {
		return nil, fmt.Errorf("prune exhausted timers: %w", err)
	}
	// Polling wakes future-only topics after enqueueing their first event.
	// Announcements are not claims: both announced and unannounced events resume.
	threads, err := q.PendingTickerTopics(ctx, db.PendingTickerTopicsParams{ChatID: chatID, TopicLimit: int64(limit)})
	if err != nil {
		return nil, fmt.Errorf("list topics with pending timer events: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit timer recovery: %w", err)
	}
	return topicIDs(threads), nil
}

func (s *Store) ActiveTickerChats(ctx context.Context, allowed []int64, now time.Time) ([]int64, error) {
	nowNs, err := tickerTimestamp(now)
	if err != nil {
		return nil, err
	}
	if len(allowed) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(allowed)
	if err != nil {
		return nil, fmt.Errorf("encode allowed timer chats: %w", err)
	}
	chats, err := s.q.ActiveTickerChats(ctx, db.ActiveTickerChatsParams{AllowedChatIds: string(encoded), Now: nowNs})
	if err != nil {
		return nil, fmt.Errorf("list active timer chats: %w", err)
	}
	return chats, nil
}

func (s *Store) FireTickers(ctx context.Context, chatID int64, now time.Time, limit int) (int, error) {
	nowNs, err := tickerTimestamp(now)
	if err != nil {
		return 0, err
	}
	if limit <= 0 {
		return 0, fmt.Errorf("positive timer firing limit required")
	}
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin timer firing: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	threads, err := q.DueTickerTopics(ctx, db.DueTickerTopicsParams{ChatID: chatID, Now: nowNs, TopicLimit: int64(limit)})
	if err != nil {
		return 0, fmt.Errorf("list due timer topics: %w", err)
	}
	fired, err := fireTickerTopics(ctx, q, chatID, threads, nowNs, limit)
	if err != nil {
		return 0, err
	}
	if fired == 0 {
		return 0, nil
	}
	if err := q.DeleteExhaustedTickers(ctx, chatID); err != nil {
		return 0, fmt.Errorf("prune exhausted timers: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit timer firing: %w", err)
	}
	return fired, nil
}

func skipMissedTickerDeadlines(ctx context.Context, q *db.Queries, overdue []db.SessionTicker, nowNs int64) error {
	for _, row := range overdue {
		// The elapsed distance can span the full unsigned range. Advance
		// from now by the remaining fraction of the original interval.
		elapsed := uint64(nowNs) - uint64(row.NextAt)
		delta := row.IntervalNs - int64(elapsed%uint64(row.IntervalNs))
		if err := moveTicker(ctx, q, row, nowNs, delta); err != nil {
			return fmt.Errorf("advance missed timer deadline: %w", err)
		}
	}
	return nil
}

func nextDueTicker(ctx context.Context, q *db.Queries, chatID, threadID, nowNs int64) (db.SessionTicker, error) {
	return q.NextDueTicker(ctx, db.NextDueTickerParams{
		ChatID: chatID, ThreadID: threadID, Now: nowNs, LastPendingSlot: maxPendingTickerEvents - 1,
	})
}

func fireTickerTopics(ctx context.Context, q *db.Queries, chatID int64, threads []int64, nowNs int64, limit int) (int, error) {
	fired := 0
	// Give each due topic a slot before returning to a topic with a backlog.
	// A full topic keeps its next deadline and releases SQLite for others.
	for i := 0; fired < limit && len(threads) > 0; {
		if i == len(threads) {
			i = 0
		}
		row, err := nextDueTicker(ctx, q, chatID, threads[i], nowNs)
		if errors.Is(err, sql.ErrNoRows) {
			threads = slices.Delete(threads, i, i+1)
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("read next timer deadline: %w", err)
		}
		var last int64
		if tickerExhausted(row, row.NextAt, row.IntervalNs) {
			last = 1
		}
		if err := q.InsertTickerEvent(ctx, db.InsertTickerEventParams{
			ChatID: chatID, ThreadID: row.ThreadID, Name: row.Name, Description: row.Description, ScheduledAt: row.NextAt,
			LastTrigger: last,
		}); err != nil {
			return 0, fmt.Errorf("insert timer event: %w", err)
		}
		if err := moveTicker(ctx, q, row, row.NextAt, row.IntervalNs); err != nil {
			return 0, fmt.Errorf("advance timer deadline: %w", err)
		}
		fired++
		i++
	}
	return fired, nil
}

func tickerTimestamp(at time.Time) (int64, error) {
	if at.Before(time.Unix(0, math.MinInt64)) || at.After(time.Unix(0, math.MaxInt64)) {
		return 0, fmt.Errorf("timer date is outside the supported clock range")
	}
	return at.UnixNano(), nil
}

func tickerExhausted(row db.SessionTicker, base, delta int64) bool {
	return row.ExpiresAt.Valid && (base > math.MaxInt64-delta || base+delta > row.ExpiresAt.Int64)
}

func moveTicker(ctx context.Context, q *db.Queries, row db.SessionTicker, base, delta int64) error {
	if tickerExhausted(row, base, delta) {
		_, err := q.RemoveTicker(ctx, db.RemoveTickerParams{ChatID: row.ChatID, ThreadID: row.ThreadID, Name: row.Name})
		return err
	}
	if base > math.MaxInt64-delta {
		return fmt.Errorf("next deadline for timer %q is outside the supported clock range", row.Name)
	}
	return q.AdvanceTicker(ctx, db.AdvanceTickerParams{
		ChatID: row.ChatID, ThreadID: row.ThreadID, Name: row.Name, NextAt: base + delta,
	})
}

func (s *Store) PendingTickerTopics(ctx context.Context, chatID int64, limit int) ([]int, error) {
	threads, err := s.q.PendingTickerTopics(ctx, db.PendingTickerTopicsParams{ChatID: chatID, TopicLimit: int64(limit)})
	if err != nil {
		return nil, fmt.Errorf("list topics with pending timer events: %w", err)
	}
	return topicIDs(threads), nil
}

func (s *Store) HasPendingTickerEvents(ctx context.Context, key conversation.Key) (bool, error) {
	return hasPendingTickerEvents(ctx, s.q, key)
}

func hasPendingTickerEvents(ctx context.Context, q *db.Queries, key conversation.Key) (bool, error) {
	pending, err := q.HasPendingTickerEvents(ctx, db.HasPendingTickerEventsParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
	if err != nil {
		return false, fmt.Errorf("check pending timer events: %w", err)
	}
	return pending, nil
}

func topicIDs(threads []int64) []int {
	ids := make([]int, len(threads))
	for i, id := range threads {
		ids[i] = int(id)
	}
	return ids
}

func (s *Store) AnnounceTickerEvents(ctx context.Context, key conversation.Key, limit int) ([]conversation.TickerEvent, error) {
	rows, err := s.q.AnnounceTickerEvents(ctx, db.AnnounceTickerEventsParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), EventLimit: int64(limit)})
	if err != nil {
		return nil, fmt.Errorf("mark timer progress attempted: %w", err)
	}
	return tickerEvents(rows), nil
}

func (s *Store) TakeTickerEvents(ctx context.Context, key conversation.Key, limit int) ([]conversation.TickerEvent, error) {
	return takeTickerEvents(ctx, s.q, key, limit)
}

func takeTickerEvents(ctx context.Context, q *db.Queries, key conversation.Key, limit int) ([]conversation.TickerEvent, error) {
	rows, err := q.TakeTickerEvents(ctx, db.TakeTickerEventsParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), EventLimit: int64(limit)})
	if err != nil {
		return nil, fmt.Errorf("claim timer events: %w", err)
	}
	return tickerEvents(rows), nil
}

func tickerEvents(rows []db.SessionTickerEvent) []conversation.TickerEvent {
	// SQLite makes no ordering guarantee for RETURNING rows.
	slices.SortFunc(rows, func(a, b db.SessionTickerEvent) int {
		if a.ScheduledAt != b.ScheduledAt {
			return cmp.Compare(a.ScheduledAt, b.ScheduledAt)
		}
		return cmp.Compare(a.ID, b.ID)
	})
	events := make([]conversation.TickerEvent, len(rows))
	for i, row := range rows {
		events[i] = conversation.TickerEvent{
			ID: row.ID, Announced: row.Announced != 0, Last: row.LastTrigger != 0, Name: row.Name, Description: row.Description,
			ScheduledAt: time.Unix(0, row.ScheduledAt).UTC(),
		}
	}
	return events
}
