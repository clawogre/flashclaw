package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/db"
	"flashclaw/internal/timers"
)

func (h *TextHistory) SetTicker(ctx context.Context, key conversation.Key, plan conversation.Ticker) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	return h.store.setTicker(ctx, h.scope, plan, conversation.PersistedToolTurn(ctx, key))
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
		out = append(out, toTickerEvent(event))
	}
	return out
}

func toTickerEvent(event TimerEvent) conversation.TickerEvent {
	return conversation.TickerEvent{
		ID: event.ID, Last: event.Last, Announced: event.AnnounceAttempted, OriginTurnID: event.OriginTurnID,
		Name: event.Name, Description: event.Description, ScheduledAt: time.Unix(0, event.ScheduledAt).UTC(), Command: event.Command, Result: event.Result,
	}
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
	err := h.store.write(ctx, func(q *db.Queries) error {
		var err error
		events, err = tickerEvents(ctx, q, h.scope.id, limit, true)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := changed(q.MarkTickerAnnounced(ctx, db.MarkTickerAnnouncedParams{ConversationID: h.scope.id, EventID: event.ID})); err != nil {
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
	target := EventTarget{TurnID: turnID, Generation: settings.Generation, Now: time.Now()}
	events, err := h.prepareTickerEvents(ctx, key, target, limit)
	if err != nil || len(events) == 0 {
		return "", err
	}
	id, events, err := h.claimTickerBatch(ctx, key, target, events)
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
	return h.PrepareTickerTurnForDelivery(claimed, nil)
}

// PrepareTickerTurnForDelivery presents bounded native user evidence from one
// original task. The adapter is notified only once that exact batch commits.
func (h *TextHistory) PrepareTickerTurnForDelivery(claimed func(int64, []conversation.TickerEvent), preview func(context.Context, int64, int64) (string, func(int64))) conversation.PrepareTickerBatch {
	return func(ctx context.Context, key conversation.Key, limit int) (string, func(context.Context) (int64, error), error) {
		if err := h.check(ctx, key); err != nil {
			return "", nil, err
		}
		settings, err := h.store.Settings(ctx, h.scope)
		if err != nil {
			return "", nil, err
		}
		target := EventTarget{Generation: settings.Generation, MemoryExcluded: h.excluded}
		events, err := h.prepareTickerEvents(ctx, key, target, limit)
		if err != nil || len(events) == 0 {
			return "", nil, err
		}
		batch := toTickerEvents(events)
		text := h.renderTicker(batch)
		var bindDelivery func(int64)
		origin := batch[0].OriginTurnID
		if preview != nil && origin > 0 && !slices.ContainsFunc(batch, func(event conversation.TickerEvent) bool { return event.OriginTurnID != origin }) {
			evidence, bind := preview(ctx, origin, target.Generation)
			if evidence != "" && bind != nil {
				candidate := text + "\n\n" + evidence
				if tickerEvidenceFits(ctx, candidate) {
					text, bindDelivery = candidate, bind
				}
			}
		}
		return text, func(ctx context.Context) (int64, error) {
			if err := h.check(ctx, key); err != nil {
				return 0, err
			}
			target.Now = time.Now()
			id, committed, err := h.claimTickerBatch(ctx, key, target, events)
			if err == nil {
				if bindDelivery != nil && id > 0 && !slices.ContainsFunc(committed, func(event TimerEvent) bool { return event.OriginTurnID != origin }) {
					bindDelivery(id)
				}
				if claimed != nil {
					claimed(id, toTickerEvents(committed))
				}
			}
			return id, err
		}, nil
	}
}

func tickerEvidenceFits(ctx context.Context, candidate string) bool {
	if probe := conversation.TickerRequestProbe(ctx); probe != nil {
		return probe(candidate) == nil
	}
	if room, bounded := conversation.TickerRequestRoom(ctx); bounded {
		wire, err := json.Marshal(candidate)
		return err == nil && len(wire)+tickerBatchWireOverhead <= room
	}
	return false
}

// Keep command batches in the queue until the provider has accepted the
// request. A crash after saving the history step can replay the same result.
func (h *TextHistory) claimTickerBatch(ctx context.Context, key conversation.Key, target EventTarget, events []TimerEvent) (int64, []TimerEvent, error) {
	target.ExpectedTickerIDs = timerIDs(events)
	if slices.ContainsFunc(events, func(event TimerEvent) bool { return event.Command != nil }) {
		target.RetainUntilAck = conversation.OnTickerRequestAccepted(ctx, func(ctx context.Context) error {
			if err := h.check(ctx, key); err != nil {
				return err
			}
			err := h.store.write(ctx, func(q *db.Queries) error {
				current, err := q.GetGeneration(ctx, h.scope.id)
				if err != nil {
					return err
				}
				if current != target.Generation {
					return ErrConflict
				}
				return deleteTickerEvents(ctx, q, h.scope.id, events)
			})
			for _, event := range events {
				servicelog.Debug(ctx, "dispatched ticker event cleanup finished", zap.Int64("conversation_id", h.scope.id), zap.Int64("event_id", event.ID),
					zap.Bool("removed", err == nil), zap.Error(err))
			}
			return err
		})
	}
	id, committed, err := h.store.ClaimTickerEvents(ctx, h.scope, target, len(events))
	for _, event := range events {
		claimed := err == nil && slices.ContainsFunc(committed, func(got TimerEvent) bool { return got.ID == event.ID })
		servicelog.Debug(ctx, "ticker event claim finished", zap.Int64("conversation_id", h.scope.id), zap.Int64("event_id", event.ID),
			zap.String("name", event.Name), zap.Time("scheduled_at", time.Unix(0, event.ScheduledAt)), zap.Int64("sqlite_turn_id", id),
			zap.Int64("generation", target.Generation), zap.Bool("claimed", claimed),
			zap.Bool("retain_until_ack", target.RetainUntilAck), zap.Error(err))
		if claimed {
			servicelog.RecordTickerDispatch(ctx, event.ID)
		}
	}
	return id, committed, err
}

// WorkSource gives the scheduler authorized native identities. Target IDs
// are scheduler bookkeeping and confer no authority to open a conversation.
func (c *Channels) WorkSource(channel, connector, principal string, authorize Authorize, wake func(context.Context, ScopedIdentity, bool)) timers.Source {
	return timers.Source{Name: channel, Discover: func(ctx context.Context, now time.Time, cursor int64) ([]timers.Target, int64, error) {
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

// resumeTickers skips occurrences through the restart cutoff without claiming queued events.
func (s *Store) resumeTickers(ctx context.Context, scope Scope, cutoff time.Time) error {
	if err := s.check(scope); err != nil {
		return err
	}
	if !tickerTimeInRange(cutoff) {
		return errors.New("ticker recovery is outside the supported clock range")
	}
	return s.write(ctx, func(q *db.Queries) error {
		at := cutoff.UnixNano()
		stale, err := q.ListStaleTickers(ctx, db.ListStaleTickersParams{ConversationID: scope.id, Cutoff: at})
		if err != nil {
			return err
		}
		for _, plan := range stale {
			delta := uint64(at) - uint64(plan.NextAt)
			remainder := int64(delta % uint64(plan.IntervalNs))
			delay := plan.IntervalNs - remainder
			if at > math.MaxInt64-delay || (plan.ExpiresAt.Valid && at+delay > plan.ExpiresAt.Int64) {
				err = q.DeleteScheduledTicker(ctx, db.DeleteScheduledTickerParams{ConversationID: scope.id, Name: plan.Name})
			} else {
				err = q.AdvanceTicker(ctx, db.AdvanceTickerParams{NextAt: at + delay, ConversationID: scope.id, Name: plan.Name})
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) hasChannelWork(ctx context.Context, scope Scope, now time.Time) (bool, error) {
	active, err := s.queries.HasChannelWork(ctx, db.HasChannelWorkParams{ConversationID: scope.id, NowAt: now.UnixNano()})
	return active != 0, err
}
