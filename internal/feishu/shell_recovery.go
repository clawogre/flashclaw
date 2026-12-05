package feishu

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"flashclaw/internal/storage/sqlite"
)

// shellRecoveryGate belongs to the service instance that owns writer. Every
// worker for that instance must share the gate before admitting shell tasks.
// authorize must consult current access using only concurrency-safe in-memory
// state. SQLite also calls it inside the recovery transaction.
type shellRecoveryGate struct {
	writer    *sqlite.Store
	authorize func(context.Context, sqlite.FeishuScope) bool

	mu         sync.Mutex
	recoveries map[sqlite.FeishuMapping]*shellRecoveryAttempt
}

type shellRecoveryAttempt struct {
	done    chan struct{}
	err     error // Published by closing done.
	pending bool  // Protected by the gate mutex.
}

// shellRecoveryWake identifies the mapping with a pending completion at
// recovery commit. Future Feishu service wiring owns this wake and must route
// it to that mapping's completion lifecycle, which revalidates access and
// current-generation pending work before claiming it.
type shellRecoveryWake struct {
	mapping sqlite.FeishuMapping
}

func newShellRecoveryGate(writer *sqlite.Store, authorize func(context.Context, sqlite.FeishuScope) bool) *shellRecoveryGate {
	return &shellRecoveryGate{
		writer: writer, authorize: authorize,
		recoveries: make(map[sqlite.FeishuMapping]*shellRecoveryAttempt),
	}
}

func (g *shellRecoveryGate) checkAdmission(ctx context.Context, mapping sqlite.FeishuMapping) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g.writer == nil || g.authorize == nil || !mapping.Valid() {
		return errors.New("Feishu shell admission requires a writer, authorizer and valid mapping")
	}
	allowed := g.authorize(ctx, mapping.Scope)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !allowed {
		return errors.New("unauthorized Feishu shell admission")
	}
	return nil
}

// admit gates task admission. A nil error permits admission, with an optional
// wake handed to at most one authorized caller. Waiters can cancel independently.
func (g *shellRecoveryGate) admit(ctx context.Context, mapping sqlite.FeishuMapping) (*shellRecoveryWake, error) {
	if err := g.checkAdmission(ctx, mapping); err != nil {
		return nil, err
	}

	g.mu.Lock()
	// A successful entry proves this exact mapping against the append-only store.
	attempt, exists := g.recoveries[mapping]
	if !exists {
		attempt = &shellRecoveryAttempt{done: make(chan struct{})}
		g.recoveries[mapping] = attempt
	}
	g.mu.Unlock()

	if exists {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-attempt.done:
		}
	} else {
		g.recover(ctx, mapping, attempt)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if attempt.err != nil {
		return nil, attempt.err
	}
	if err := g.checkAdmission(ctx, mapping); err != nil {
		return nil, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !attempt.pending {
		return nil, nil
	}
	attempt.pending = false
	return &shellRecoveryWake{mapping: mapping}, nil
}

func (g *shellRecoveryGate) recover(ctx context.Context, mapping sqlite.FeishuMapping, attempt *shellRecoveryAttempt) {
	bound, err := g.writer.BindFeishuShellRecovery(ctx, mapping.Key, mapping.Scope, g.authorize)
	var pending bool
	if err == nil {
		pending, err = bound.RecoverShellJobs(ctx)
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		attempt.err = fmt.Errorf("recover Feishu shell jobs for admission: %w", err)
		delete(g.recoveries, mapping)
	}
	// Keep a committed recovery even if this caller subsequently loses admission.
	attempt.pending = pending
	close(attempt.done)
}
