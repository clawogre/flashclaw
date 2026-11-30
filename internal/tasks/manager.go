package tasks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

const (
	maxQueued = 8
	dbTimeout = 3 * time.Second
	jobLimit  = 3 * time.Hour
)

var errJobTimeLimit = errors.New("background task reached its time limit")

type job struct {
	id    int64
	scope Scope
	spec  Spec
}

type Manager struct {
	ctx       context.Context
	owner     Owner
	store     Store
	workspace string
	logger    *zap.Logger

	// Serialize bounded registration and cancel writes so an acknowledgement
	// is published before a concurrent queued cancellation can terminalize it.
	admission sync.Mutex

	// Protect the FIFO and running handle. Storage, sends, and process waits
	// run outside this mutex. SQLite predicates arbitrate durable transitions.
	mu           sync.Mutex
	queue        []job
	activeID     int64
	activeScope  Scope
	cancelActive context.CancelFunc
	workReady    chan struct{}
	sendReady    chan struct{}
	acks         chan Task
}

// New interrupts durable work left by the previous process. The caller runs
// one Work and one Dispatch for this manager, then joins them before closing
// the store. The service context owns both loops.
func New(ctx context.Context, owner Owner, store Store, workspace string, logger *zap.Logger) (*Manager, error) {
	dbCtx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	if err := store.RecoverTasks(dbCtx, owner); err != nil {
		return nil, fmt.Errorf("recover background tasks (%T)", err)
	}
	return &Manager{
		ctx: ctx, owner: owner, store: store, workspace: workspace, logger: logger,
		workReady: make(chan struct{}, 1), sendReady: make(chan struct{}, 1), acks: make(chan Task, maxQueued),
	}, nil
}

func (m *Manager) FindLaunch(ctx context.Context, launch Launch) (int64, error) {
	if launch.Owner != m.owner {
		return 0, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return m.store.FindTaskLaunch(ctx, launch)
}

func (m *Manager) Register(ctx context.Context, launch Launch, spec Spec) (int64, error) {
	if launch.Owner != m.owner || launch.MessageID <= 0 {
		return 0, ErrNotFound
	}
	spec, err := spec.validate()
	if err != nil {
		return 0, err
	}
	m.admission.Lock()
	defer m.admission.Unlock()
	if ctx.Err() != nil || m.ctx.Err() != nil {
		return 0, errors.New("task registration canceled")
	}
	dbCtx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	id, err := m.store.FindTaskLaunch(dbCtx, launch)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, ErrNotFound) {
		m.warn("Background task launch lookup failed", err)
		return 0, errors.New("task registration unavailable")
	}
	m.mu.Lock()
	full := len(m.queue) >= maxQueued
	m.mu.Unlock()
	if full {
		return 0, ErrQueueFull
	}
	id, err = m.store.InsertTask(dbCtx, launch, spec.Description)
	if err != nil {
		m.warn("Background task registration failed", err)
		// A failed write can leave a committed row without a spec in memory.
		// It must never be claimed. Resolve it if storage is available again.
		recoveryCtx, stop := context.WithTimeout(context.WithoutCancel(m.ctx), dbTimeout)
		orphan, lookupErr := m.store.FindTaskLaunch(recoveryCtx, launch)
		stop()
		if lookupErr == nil {
			m.interrupt(orphan)
		}
		return 0, errors.New("task registration unavailable")
	}

	// Publish the best-effort acknowledgement before the worker or cancel
	// path can produce a terminal notification. No network I/O runs here.
	select {
	case m.acks <- Task{ID: id, Scope: launch.Scope}:
		signal(m.sendReady)
	default:
		m.logger.Warn("Background task acknowledgement queue full", zap.Int64("task_id", id))
	}
	m.mu.Lock()
	m.queue = append(m.queue, job{id: id, scope: launch.Scope, spec: spec})
	m.mu.Unlock()
	signal(m.workReady)
	return id, nil
}

func (m *Manager) List(ctx context.Context, scope Scope) ([]Task, error) {
	if scope.Owner != m.owner {
		return nil, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return m.store.ListTasks(ctx, scope)
}

func (m *Manager) Get(ctx context.Context, scope Scope, id int64) (Task, error) {
	if scope.Owner != m.owner {
		return Task{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return m.store.GetTask(ctx, scope, id)
}

func (m *Manager) Cancel(ctx context.Context, scope Scope, id int64) (Task, error) {
	if scope.Owner != m.owner {
		return Task{}, ErrNotFound
	}
	m.admission.Lock()
	defer m.admission.Unlock()
	dbCtx, cancel := context.WithTimeout(ctx, dbTimeout)
	task, err := m.store.RequestTaskCancel(dbCtx, scope, id)
	cancel()
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Task{}, err
		}
		m.warn("Background task cancel write returned an error", err)
		// A RETURNING statement can report an error after its change is
		// visible. Read with a fresh deadline before deciding whether to stop.
		readCtx, stop := context.WithTimeout(context.WithoutCancel(m.ctx), dbTimeout)
		current, readErr := m.store.GetTask(readCtx, scope, id)
		stop()
		if readErr != nil {
			// The in-memory handle can prove the scope even during a DB outage.
			m.mu.Lock()
			if m.activeID == id && m.activeScope == scope {
				m.cancelActive()
			}
			queued := m.removeQueued(scope, id)
			m.mu.Unlock()
			if queued {
				m.interrupt(id)
			} else {
				signal(m.sendReady)
			}
			return Task{}, err
		}
		if current.Status == Queued || current.Status == Running && !current.CancelRequested {
			return Task{}, err
		}
		task = current
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch task.Status {
	case Running:
		if m.activeID == id && m.activeScope == scope {
			m.cancelActive()
		}
	case Canceled:
		m.removeQueued(scope, id)
		signal(m.sendReady)
	}
	return task, nil
}

// removeQueued requires mu.
func (m *Manager) removeQueued(scope Scope, id int64) bool {
	if i := slices.IndexFunc(m.queue, func(j job) bool { return j.id == id && j.scope == scope }); i >= 0 {
		m.queue = slices.Delete(m.queue, i, i+1)
		return true
	}
	return false
}

func (m *Manager) Work() {
	for m.ctx.Err() == nil {
		j, ctx := m.take()
		if j.id == 0 {
			select {
			case <-m.ctx.Done():
				return
			case <-m.workReady:
			}
			continue
		}
		m.work(ctx, j)
		m.mu.Lock()
		m.cancelActive()
		m.activeID, m.activeScope, m.cancelActive = 0, Scope{}, nil
		m.mu.Unlock()
	}
}

func (m *Manager) take() (job, context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.queue) == 0 || m.ctx.Err() != nil {
		return job{}, nil
	}
	j := m.queue[0]
	m.queue = slices.Delete(m.queue, 0, 1)
	ctx, cancel := context.WithTimeoutCause(m.ctx, jobLimit, errJobTimeLimit)
	m.activeID, m.activeScope, m.cancelActive = j.id, j.scope, cancel
	return j, ctx
}

func (m *Manager) work(ctx context.Context, j job) {
	dbCtx, cancel := context.WithTimeout(m.ctx, dbTimeout)
	claimed, err := m.store.ClaimTask(dbCtx, j.id, j.spec.Steps[0].Name)
	cancel()
	if err != nil {
		m.warn("Background task claim failed", err)
		m.interrupt(j.id)
		return
	}
	if !claimed {
		return
	}
	outcome := m.pipeline(ctx, j)
	// After shutdown stops the runner, leave any pending delivery for the
	// next startup. Persist the outcome while the store is still open.
	dbCtx, cancel = context.WithTimeout(context.WithoutCancel(m.ctx), dbTimeout)
	err = m.store.FinishTask(dbCtx, j.id, outcome)
	cancel()
	if err != nil {
		m.warn("Background task completion write failed", err)
		m.interrupt(j.id)
	}
	signal(m.sendReady)
}

func (m *Manager) pipeline(ctx context.Context, j job) Outcome {
	for i, step := range j.spec.Steps {
		if i > 0 {
			dbCtx, cancel := context.WithTimeout(ctx, dbTimeout)
			recorded, err := m.store.SetTaskStep(dbCtx, j.id, step.Name)
			cancel()
			if err != nil || !recorded {
				if err != nil && ctx.Err() == nil {
					m.warn("Background task stage write failed", err)
				}
				return stoppedOutcome(ctx)
			}
		}
		final := i == len(j.spec.Steps)-1
		result, err := tools.RunManagedStep(ctx, m.workspace, step.Command, final)
		switch {
		case ctx.Err() != nil:
			return stoppedOutcome(ctx)
		case errors.Is(err, tools.ErrShellAsynchronous):
			return Outcome{Status: Failed, Diagnostic: StepAsync}
		case err != nil:
			return Outcome{Status: Failed, Diagnostic: StepError}
		case result.ExitCode != 0:
			return Outcome{Status: Failed, Diagnostic: StepExit, ExitCode: result.ExitCode}
		}
		if final {
			link, diagnostic := resultURL(result.Stdout, result.StdoutTruncated)
			if diagnostic != "" && j.spec.RequireResultURL {
				return Outcome{Status: Failed, Diagnostic: diagnostic}
			}
			return Outcome{Status: Succeeded, ResultURL: link}
		}
	}
	return Outcome{Status: Interrupted}
}

func stoppedOutcome(ctx context.Context) Outcome {
	if errors.Is(context.Cause(ctx), errJobTimeLimit) {
		return Outcome{Status: Failed, Diagnostic: TimeLimit}
	}
	return Outcome{Status: Interrupted}
}

func (m *Manager) interrupt(id int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.ctx), dbTimeout)
	defer cancel()
	if err := m.store.InterruptTask(ctx, id); err != nil {
		m.warn("Background task interruption write failed", err)
	}
	signal(m.sendReady)
}

func (m *Manager) warn(message string, err error) {
	m.logger.Warn(message, zap.String("error_type", fmt.Sprintf("%T", err)))
}

func signal(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}
