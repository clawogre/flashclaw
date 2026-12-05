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
	done      chan struct{}
	err       error // Published by closing done.
	pending   bool  // Protected by the gate mutex.
	enqueuing bool  // Protected by the gate mutex.
}

// enqueueShellRecoveryWake attempts synchronous acceptance by the verified
// mapping's original conversation queue. The callback must honor cancellation
// before acceptance. True means the queue accepted the wake, even if ctx was
// canceled afterward. False means definitely not accepted.
// Acceptance is local to the queue. The consumer must revalidate the exact
// mapping, authorization and current generation before claiming durable work.
type enqueueShellRecoveryWake func(context.Context, sqlite.FeishuMapping) bool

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
		return errors.New("cannot admit Feishu shell recovery without a writer, authorizer and valid mapping")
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

// admit gates task admission. An optional enqueue runs after recovery commits.
// Overlapping admissions skip an in-flight enqueue. A later authorized
// admission can retry a wake that the queue did not accept. The returned error
// describes admission. Acceptance is recorded even if admission is later denied.
func (g *shellRecoveryGate) admit(ctx context.Context, mapping sqlite.FeishuMapping, enqueue enqueueShellRecoveryWake) error {
	if err := g.checkAdmission(ctx, mapping); err != nil {
		return err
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
			return ctx.Err()
		case <-attempt.done:
		}
	} else {
		g.recover(ctx, mapping, attempt)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if attempt.err != nil {
		return attempt.err
	}

	g.mu.Lock()
	tryEnqueue := enqueue != nil && attempt.pending && !attempt.enqueuing
	if tryEnqueue {
		attempt.enqueuing = true
	}
	g.mu.Unlock()

	err := g.checkAdmission(ctx, mapping)
	if !tryEnqueue {
		return err
	}

	accepted := err == nil && enqueue(ctx, mapping)
	g.mu.Lock()
	attempt.enqueuing = false
	if accepted {
		attempt.pending = false
	}
	g.mu.Unlock()

	if err != nil {
		return err
	}
	return g.checkAdmission(ctx, mapping)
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
