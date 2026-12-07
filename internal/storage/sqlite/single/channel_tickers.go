package single

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/timers"
)

func (h *TextHistory) SetTicker(ctx context.Context, key conversation.Key, plan conversation.Ticker) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	return h.store.SetTicker(ctx, h.scope, plan)
}

func (h *TextHistory) RemoveTicker(ctx context.Context, key conversation.Key, name string) (bool, error) {
	if err := h.check(ctx, key); err != nil {
		return false, err
	}
	return h.store.RemoveTicker(ctx, h.scope, name)
}

func (h *TextHistory) ListTickers(ctx context.Context, key conversation.Key, now time.Time) ([]conversation.Ticker, error) {
	if err := h.check(ctx, key); err != nil {
		return nil, err
	}
	plans, err := h.store.ListTickers(ctx, h.scope)
	if err != nil {
		return nil, err
	}
	active := make([]conversation.Ticker, 0, len(plans))
	for _, plan := range plans {
		if plan.ExpiresAt == nil || !plan.ExpiresAt.Before(now) {
			active = append(active, plan)
		}
	}
	return active, nil
}

func (h *TextHistory) HasPendingTickerEvents(ctx context.Context, key conversation.Key) (bool, error) {
	if err := h.check(ctx, key); err != nil {
		return false, err
	}
	events, err := h.store.TickerEvents(ctx, h.scope, 1, false)
	return len(events) != 0, err
}

func toTickerEvents(events []TimerEvent) []conversation.TickerEvent {
	out := make([]conversation.TickerEvent, 0, len(events))
	for _, event := range events {
		out = append(out, conversation.TickerEvent{
			ID: event.ID, Last: event.Last, Announced: event.AnnounceAttempted,
			Name: event.Name, Description: event.Description, ScheduledAt: time.Unix(0, event.ScheduledAt).UTC(),
		})
	}
	return out
}

func timerIDs(events []TimerEvent) []int64 {
	ids := make([]int64, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.ID)
	}
	return ids
}

func (h *TextHistory) AnnounceTickerEvents(ctx context.Context, key conversation.Key, limit int) ([]conversation.TickerEvent, error) {
	if err := h.check(ctx, key); err != nil {
		return nil, err
	}
	if limit < 1 || limit > maxPendingEvents {
		return nil, fmt.Errorf("invalid ticker announcement page")
	}
	var events []TimerEvent
	err := h.store.write(ctx, func(tx *sql.Tx) error {
		var err error
		events, err = tickerEvents(ctx, tx, h.scope.id, limit, true)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := changed(tx.ExecContext(ctx, `UPDATE ticker_events SET announce_attempted=1 WHERE conversation_id=? AND id=?`, h.scope.id, event.ID)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return toTickerEvents(events), nil
}

func (h *TextHistory) renderTicker(events []conversation.TickerEvent) string {
	if len(events) == 0 {
		return ""
	}
	if h.identity.Channel == "feishu" {
		return conversation.FeishuTickerInput(events)
	}
	return conversation.TickerInput(events)
}

func (h *TextHistory) ClaimTickerInputs(ctx context.Context, key conversation.Key, turnID int64, limit int, claimed func(int64, []conversation.TickerEvent)) (string, error) {
	if err := h.check(ctx, key); err != nil {
		return "", err
	}
	settings, err := h.store.Settings(ctx, h.scope)
	if err != nil {
		return "", err
	}
	id, events, err := h.store.ClaimTickerEvents(ctx, h.scope, EventTarget{TurnID: turnID, Generation: settings.Generation, Now: time.Now()}, limit)
	if err != nil {
		return "", err
	}
	batch := toTickerEvents(events)
	if len(batch) != 0 && claimed != nil {
		claimed(id, batch)
	}
	return h.renderTicker(batch), nil
}

func (h *TextHistory) PrepareTickerTurn(claimed func(int64, []conversation.TickerEvent)) conversation.PrepareTickerBatch {
	return func(ctx context.Context, key conversation.Key, limit int) (string, func(context.Context) (int64, error), error) {
		if err := h.check(ctx, key); err != nil {
			return "", nil, err
		}
		settings, err := h.store.Settings(ctx, h.scope)
		if err != nil {
			return "", nil, err
		}
		events, err := h.store.TickerEvents(ctx, h.scope, limit, false)
		if err != nil || len(events) == 0 {
			return "", nil, err
		}
		batch := toTickerEvents(events)
		target := EventTarget{Generation: settings.Generation, MemoryExcluded: h.excluded, ExpectedTickerIDs: timerIDs(events)}
		return h.renderTicker(batch), func(ctx context.Context) (int64, error) {
			if err := h.check(ctx, key); err != nil {
				return 0, err
			}
			target.Now = time.Now()
			id, committed, err := h.store.ClaimTickerEvents(ctx, h.scope, target, len(events))
			if err == nil && claimed != nil {
				claimed(id, toTickerEvents(committed))
			}
			return id, err
		}, nil
	}
}

// WorkSource gives the scheduler authorized native identities. Target IDs
// are scheduler bookkeeping and confer no authority to open a conversation.
func (c *Channels) WorkSource(channel, connector, principal string, authorize Authorize, wake func(context.Context, ScopedIdentity, bool)) timers.Source {
	return timers.Source{Discover: func(ctx context.Context, now time.Time, cursor int64) ([]timers.Target, int64, error) {
		page, next, err := c.store.AuthorizedPage(ctx, channel, connector, principal, cursor, 32, authorize)
		if err != nil {
			return nil, cursor, err
		}
		var targets []timers.Target
		for _, candidate := range page {
			if err := c.recover(ctx, candidate.Scope); err != nil {
				return nil, cursor, err
			}
			active, err := c.store.hasChannelWork(ctx, candidate.Scope, now)
			if err != nil {
				return nil, cursor, err
			}
			if !active {
				continue
			}
			targets = append(targets, timers.Target{
				ID: candidate.Scope.ID(),
				Open: func(ctx context.Context) (timers.Operations, error) {
					if err := authorize(ctx, candidate.Identity); err != nil {
						return timers.Operations{}, err
					}
					pending := func(ctx context.Context) ([]int, error) {
						if err := authorize(ctx, candidate.Identity); err != nil {
							return nil, err
						}
						events, err := c.store.TickerEvents(ctx, candidate.Scope, 1, false)
						if err != nil {
							return nil, err
						}
						pending, err := c.store.hasJobExits(ctx, candidate.Scope)
						if err != nil {
							return nil, err
						}
						var lanes []int
						if len(events) != 0 {
							lanes = append(lanes, 0)
						}
						if pending {
							lanes = append(lanes, 1)
						}
						return lanes, nil
					}
					return timers.Operations{
						Recover: func(ctx context.Context, cutoff time.Time) ([]int, error) {
							if err := c.store.resumeTickers(ctx, candidate.Scope, cutoff); err != nil {
								return nil, err
							}
							return pending(ctx)
						},
						Fire: func(ctx context.Context, at time.Time, limit int) (int, error) {
							if err := authorize(ctx, candidate.Identity); err != nil {
								return 0, err
							}
							return c.store.FireTickers(ctx, candidate.Scope, at, limit)
						},
						Pending: pending,
					}, nil
				},
				Wake: func(ctx context.Context, lane int) {
					if authorize(ctx, candidate.Identity) == nil {
						wake(ctx, candidate, lane == 1)
					}
				},
			})
		}
		return targets, next, nil
	}}
}

func (s *Store) resumeTickers(ctx context.Context, scope Scope, cutoff time.Time) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT name,next_at,interval_ns,expires_at
			FROM session_tickers WHERE conversation_id=? AND next_at<?`, scope.id, cutoff.UnixNano())
		if err != nil {
			return err
		}
		type staleTicker struct {
			name           string
			next, interval int64
			expires        *int64
		}
		var stale []staleTicker
		for rows.Next() {
			var plan staleTicker
			if err := rows.Scan(&plan.name, &plan.next, &plan.interval, &plan.expires); err != nil {
				_ = rows.Close()
				return err
			}
			stale = append(stale, plan)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		at := cutoff.UnixNano()
		for _, plan := range stale {
			delta := uint64(at) - uint64(plan.next)
			remainder := int64(delta % uint64(plan.interval))
			delay := (plan.interval - remainder) % plan.interval
			if at > math.MaxInt64-delay || (plan.expires != nil && at+delay > *plan.expires) {
				_, err = tx.ExecContext(ctx, `DELETE FROM session_tickers WHERE conversation_id=? AND name=?`, scope.id, plan.name)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE session_tickers SET next_at=? WHERE conversation_id=? AND name=?`, at+delay, scope.id, plan.name)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) hasChannelWork(ctx context.Context, scope Scope, now time.Time) (bool, error) {
	var active bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM session_tickers WHERE conversation_id=? AND next_at<=?
  UNION ALL SELECT 1 FROM ticker_events WHERE conversation_id=?
  UNION ALL SELECT 1 FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
    WHERE j.conversation_id=? AND j.completion_pending=1
 )`, scope.id, now.UnixNano(), scope.id, scope.id).Scan(&active)
	return active, err
}
