package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
)

const (
	maxBackgroundShells  = 8
	shellQueryWait       = 30 * time.Second
	shellJobWriteTimeout = 5 * time.Second
)

var errShellJobsUnavailable = errors.New("shell job state is unavailable")

var queryShell = Definition{
	Name:        "query_command",
	Description: "Get the state, exit code when available, and bounded stdout and stderr of an existing background shell job in this Telegram session. If it is running, wait up to 30 seconds for completion or a same-session event before returning the latest state and output. Use the ID from " + ExecCommandName + " or a shell completion event.",
	Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"required":["id"],"properties":{"id":{"type":"string","pattern":"` + generatedid.JobPattern + `"}}}`),
}

type shellQueryWaitKey struct{}

// WithShellQueryWaitForTest shortens the query wait in synthetic fixtures.
func WithShellQueryWaitForTest(ctx context.Context, delay time.Duration) context.Context {
	return context.WithValue(ctx, shellQueryWaitKey{}, delay)
}

type shellStartResult struct {
	ID    string                     `json:"id"`
	State conversation.ShellJobState `json:"state"`
}

type backgroundProcess interface {
	output() conversation.ShellJobOutput
	liveOutput() (conversation.ShellJobOutput, *conversation.ShellJobLastLines)
	exited() <-chan struct{}
	wait() shellWaitResult
	reapGuard(kill bool)
	stop()
}

type activeShellJob struct {
	id          string
	scope       conversation.ShellJobScope
	process     backgroundProcess
	name        string
	promoted    bool
	cleaned     chan struct{}
	result      shellWaitResult
	handoff     bool
	cleaning    bool
	stopping    bool
	done        chan struct{}
	interrupted conversation.ShellJobState
	finished    bool
}

// stop requests interruption under the lifecycle lock. Only the waiter reaps.
func (job *activeShellJob) stop() {
	if !job.cleaning && !job.stopping {
		job.stopping = true
		job.process.stop()
	}
}

// BackgroundShells owns the live jobs of one transport service. The mutex
// serializes admission, interruption and completion; no wait for a process
// holds it.
type BackgroundShells struct {
	lifetime     context.Context
	store        shellJobs
	chatIDs      map[int64]struct{}
	feishu       bool
	workspace    string
	logger       *zap.Logger
	wake         func(conversation.Key)
	handoffDelay time.Duration

	mu         sync.Mutex
	active     map[string]*activeShellJob
	foreground map[*activeShellJob]struct{}
	resetEpoch map[conversation.Key]uint64
	resetting  map[conversation.Key]bool
	closed     bool
	queryWakes map[conversation.ShellJobScope]map[chan struct{}]shellExitWakes
}

// A query binding owns the IDs already used to wake that turn. BackgroundShells.mu
// protects the set, so the live signal and persisted queue cannot wake on the same ID.
type shellExitWakes map[string]struct{}

type shellJobs interface {
	ShellGeneration(context.Context, conversation.Key) (int64, error)
	CreateShellJob(context.Context, conversation.ShellJobScope, string, string) (bool, error)
	ReadShellJob(context.Context, conversation.ShellJobScope, string) (conversation.ShellJob, error)
	SaveShellJob(context.Context, conversation.ShellJobScope, conversation.ShellJob) error
}

// NewScopedBackgroundShells uses recovery already performed by the scoped lane.
func NewScopedBackgroundShells(ctx context.Context, store shellJobs, chatIDs []int64, feishu bool, workspace string, logger *zap.Logger, wake func(conversation.Key)) *BackgroundShells {
	m := newBackgroundShells(ctx, store, workspace, logger, wake)
	m.feishu = feishu
	m.chatIDs = make(map[int64]struct{}, len(chatIDs))
	for _, chatID := range chatIDs {
		m.chatIDs[chatID] = struct{}{}
	}
	context.AfterFunc(ctx, m.Close)
	return m
}

func newBackgroundShells(ctx context.Context, store shellJobs, workspace string, logger *zap.Logger, wake func(conversation.Key)) *BackgroundShells {
	delay := shellHandoffDelay
	if override, ok := ctx.Value(shellHandoffDelayKey{}).(time.Duration); ok {
		delay = override
	}
	return &BackgroundShells{
		handoffDelay: delay,
		lifetime:     ctx, store: store, workspace: workspace, logger: logger, wake: wake,
		active: make(map[string]*activeShellJob), foreground: make(map[*activeShellJob]struct{}),
		resetting: make(map[conversation.Key]bool), resetEpoch: make(map[conversation.Key]uint64),
		queryWakes: make(map[conversation.ShellJobScope]map[chan struct{}]shellExitWakes),
	}
}

// Scope captures the topic's persisted generation for a new foreground turn.
func (m *BackgroundShells) Scope(ctx context.Context, key conversation.Key) (conversation.ShellJobScope, bool) {
	if _, allowed := m.chatIDs[key.ChatID]; !allowed {
		return conversation.ShellJobScope{}, false
	}
	generation, err := m.store.ShellGeneration(ctx, key)
	if err != nil {
		if ctx.Err() == nil {
			m.logger.Warn("Background shell tools unavailable")
		}
		return conversation.ShellJobScope{}, false
	}
	return conversation.ShellJobScope{Key: key, Generation: generation}, true
}

// WithTools binds job access to the turn's original persisted generation. The
// managed executor replaces base Shell execution without granting it to a turn
// that has neither the base tool nor the standalone Telegram capability.
func (m *BackgroundShells) WithTools(ctx context.Context, scope conversation.ShellJobScope, standalone func() bool) context.Context {
	if _, allowed := m.chatIDs[scope.ChatID]; !allowed {
		return ctx
	}
	wakes := make(shellExitWakes)
	ctx = withShellQuery(ctx, queryShell, func(ctx context.Context, id string) (conversation.ShellJob, error) {
		return m.queryWithStatus(ctx, scope, wakes, func(ctx context.Context) (conversation.ShellJob, <-chan struct{}, error) {
			return m.status(ctx, scope, id)
		})
	})
	return withTurnTool(ctx, turnTool{def: execShellDefinition, available: func(hasBase bool) bool {
		return hasBase || (standalone != nil && standalone())
	}, execute: func(ctx context.Context, args string) TurnResult {
		return TurnResult{Output: invoke(ctx, args, func(a ShellArgs) (any, error) {
			return m.execute(ctx, scope, func() bool { return true }, a)
		})}
	}})
}

// WithUnavailableShellScope prevents a managed turn from bypassing job
// admission through the workspace registry when its scope could not be loaded.
func WithUnavailableShellScope(ctx context.Context) context.Context {
	return withTurnTool(ctx, turnTool{def: execShellDefinition, available: func(hasBase bool) bool { return hasBase },
		execute: func(context.Context, string) TurnResult {
			return TurnResult{Output: resultJSON(nil, errShellJobsUnavailable)}
		},
	})
}

// WithFeishuExecution binds execution, not live query, to a verified mapping and
// generation. authorized only reads in-memory state and is safe under the
// lifecycle lock. recoverMapping must be the process-owned mapping gate.
func (m *BackgroundShells) WithFeishuExecution(ctx context.Context, scope conversation.ShellJobScope, authorized func() bool, recoverMapping func(context.Context) error) context.Context {
	if !m.feishu || scope.ChatID != 0 || scope.ThreadID >= 0 || ctx.Err() != nil || authorized == nil || !authorized() || recoverMapping == nil {
		return ctx
	}
	def := execShellDefinition
	def.Description = execShellBaseDescription + " Report the ID and use query_command to check the job in this Feishu session."
	return withTurnTool(ctx, turnTool{def: def, execute: func(ctx context.Context, args string) TurnResult {
		return TurnResult{Output: invoke(ctx, args, func(a ShellArgs) (any, error) {
			if !authorized() {
				return nil, m.executionUnavailable()
			}
			if _, err := a.activityDescription(); err != nil {
				return nil, err
			}
			if err := m.checkGeneration(ctx, scope); err != nil {
				return nil, err
			}
			if err := recoverMapping(ctx); err != nil {
				return nil, errShellJobsUnavailable
			}
			result, err := m.execute(ctx, scope, authorized, a)
			if !authorized() {
				return nil, m.executionUnavailable()
			}
			return result, err
		})}
	}})
}

func (m *BackgroundShells) executionUnavailable() error {
	if m.feishu {
		return errors.New("shell execution is unavailable in this Feishu turn")
	}
	return errors.New("shell execution is unavailable in this Telegram turn")
}

// WithFeishuLiveShellQuery binds a read-only view of jobs in a verified Feishu
// mapping and generation. The live status and wait rules are shared with Telegram.
func (m *BackgroundShells) WithFeishuLiveShellQuery(ctx context.Context, scope conversation.ShellJobScope,
	authorized func(context.Context) bool, read func(context.Context, string) (conversation.ShellJob, error)) context.Context {
	if !m.feishu || scope.ChatID != 0 || scope.ThreadID >= 0 || ctx.Err() != nil || authorized == nil || read == nil || !authorized(ctx) {
		return ctx
	}
	def := queryShell
	def.Description = "Get the state, exit code when available, and bounded stdout and stderr of a background shell job in this Feishu session. If it is running, wait up to 30 seconds for completion or a same-session event before returning the latest state and output. Use the ID from " + ExecCommandName + " or a shell completion event."
	wakes := make(shellExitWakes)
	return withShellQuery(ctx, def, func(ctx context.Context, id string) (conversation.ShellJob, error) {
		return m.queryWithStatus(ctx, scope, wakes, func(ctx context.Context) (conversation.ShellJob, <-chan struct{}, error) {
			if !authorized(ctx) {
				return conversation.ShellJob{}, nil, conversation.ErrShellJobNotFound
			}
			job, done, err := m.statusWithRead(ctx, scope, id, read)
			if !authorized(ctx) {
				return conversation.ShellJob{}, nil, conversation.ErrShellJobNotFound
			}
			return job, done, err
		})
	})
}

// WithFeishuShellQuery exposes only persisted terminal jobs in the bound turn.
func WithFeishuShellQuery(ctx context.Context, read func(context.Context, string) (conversation.ShellJob, error)) context.Context {
	def := queryShell
	def.Description = "Get the persisted state, exit code when available, and bounded stdout and stderr of a finished background shell job in this Feishu session. Provide its ID."
	return withShellQuery(ctx, def, func(ctx context.Context, id string) (conversation.ShellJob, error) {
		if !generatedid.ValidJob(id) {
			return conversation.ShellJob{}, conversation.ErrShellJobNotFound
		}
		job, err := read(ctx, id)
		if ctx.Err() != nil {
			return conversation.ShellJob{}, errors.New("tool call canceled")
		}
		if errors.Is(err, conversation.ErrShellJobNotFound) {
			return conversation.ShellJob{}, conversation.ErrShellJobNotFound
		}
		if err != nil {
			return conversation.ShellJob{}, errShellJobsUnavailable
		}
		switch job.State {
		case conversation.ShellExited, conversation.ShellLaunchFailed, conversation.ShellWaitFailed,
			conversation.ShellInterruptedRestart, conversation.ShellInterruptedReset:
			return job, nil
		default:
			return conversation.ShellJob{}, errShellJobsUnavailable
		}
	})
}

func withShellQuery(ctx context.Context, def Definition, read func(context.Context, string) (conversation.ShellJob, error)) context.Context {
	return withTurnTool(ctx, turnTool{def: def, execute: func(ctx context.Context, args string) TurnResult {
		type input struct {
			ID string `json:"id"`
		}
		return TurnResult{Output: invoke(ctx, args, func(a input) (any, error) {
			if !generatedid.ValidJob(a.ID) {
				reportInvalidArguments(ctx)
			}
			servicelog.Debug(ctx, "shell job query started", zap.String("job_id", a.ID))
			job, err := read(ctx, a.ID)
			servicelog.Debug(ctx, "shell job query finished", shellJobFields(a.ID, job, err)...)
			if err == nil {
				reportActivity(ctx, queryShell.Name, conversation.ShellJobProgressName(job.Name))
				if job.State == conversation.ShellRunning {
					lines := job.LastLines
					if lines == nil {
						lines = new(conversation.ShellJobLastLines)
					}
					return struct {
						conversation.ShellJob
						*conversation.ShellJobLastLines
					}{job, lines}, nil
				}
			}
			return job, err
		})}
	}})
}

func (m *BackgroundShells) execute(ctx context.Context, scope conversation.ShellJobScope, allowed func() bool, a ShellArgs) (result any, err error) {
	ctx = servicelog.WithLogger(ctx, m.logger)
	defer func() {
		if err != nil {
			servicelog.Debug(ctx, "shell execution returned error", zap.Error(err))
		}
	}()
	description, err := a.activityDescription()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !allowed() {
		return nil, m.executionUnavailable()
	}
	changed := make(chan struct{}, 1)
	job, err := m.launch(ctx, scope, allowed, a.Command, description, changed)
	if err != nil {
		return nil, err
	}
	servicelog.Debug(ctx, "shell process started", zap.String("job_id", job.id), zap.String("description", job.name),
		zap.Int64("chat_id", scope.ChatID), zap.Int("thread_id", scope.ThreadID), zap.Int64("generation", scope.Generation))
	timer := time.NewTimer(m.handoffDelay)
	defer timer.Stop()
	return m.awaitHandoff(ctx, allowed, job, changed, timer.C)
}

func (m *BackgroundShells) launch(ctx context.Context, scope conversation.ShellJobScope, canHandoff func() bool, command, description string, changed chan<- struct{}) (*activeShellJob, error) {
	m.mu.Lock()
	epoch := m.resetEpoch[scope.Key]
	err := m.launchAllowed(ctx, scope.Key)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := m.checkGeneration(ctx, scope); err != nil {
		return nil, err
	}
	reportActivity(ctx, execShellDefinition.Name, description)
	if !canHandoff() {
		return nil, m.executionUnavailable()
	}

	m.mu.Lock()
	err = m.checkLaunch(ctx, scope.Key, epoch)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// Check persisted generation around resolution. ResetTopic advances the
	// epoch under mu before changing the generation, so the final gate also
	// catches resets between the last read and spawn, including failed resets.
	if err := m.checkGeneration(ctx, scope); err != nil {
		return nil, err
	}
	sessionID, err := conversation.SessionIDFor(ctx, scope.Key)
	if err != nil {
		return nil, err
	}
	if err := m.checkGeneration(ctx, scope); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkLaunch(ctx, scope.Key, epoch); err != nil {
		return nil, err
	}
	// The final lifetime checks, spawn and registration share the reset and
	// shutdown gate. The process starter checks again before each spawn.
	process, err := startGuardedShell(m.workspace, command, sessionID, changed, func() error {
		if m.feishu && !canHandoff() {
			return m.executionUnavailable()
		}
		return m.launchAllowed(ctx, scope.Key)
	})
	if err != nil {
		return nil, err
	}
	return m.manage(scope, description, process), nil
}

// checkLaunch is called with m.mu held.
func (m *BackgroundShells) checkLaunch(ctx context.Context, key conversation.Key, epoch uint64) error {
	if m.resetEpoch[key] != epoch {
		return errors.New("shell session has changed")
	}
	if err := m.launchAllowed(ctx, key); err != nil {
		return err
	}
	// Foreground processes reserve their slot until they finish or move to active.
	if len(m.foreground)+len(m.active) >= maxBackgroundShells {
		return fmt.Errorf("background shell limit reached (%d slots); command was not started", maxBackgroundShells)
	}
	return nil
}

func (m *BackgroundShells) checkGeneration(ctx context.Context, scope conversation.ShellJobScope) error {
	generation, err := m.store.ShellGeneration(ctx, scope.Key)
	if err != nil {
		return errShellJobsUnavailable
	}
	if generation != scope.Generation {
		return errors.New("shell session has changed")
	}
	return nil
}

// launchAllowed is called with m.mu held.
func (m *BackgroundShells) launchAllowed(ctx context.Context, key conversation.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.closed || m.lifetime.Err() != nil {
		return errors.New("background shell service is stopping")
	}
	if m.resetting[key] {
		return errors.New("shell session is resetting")
	}
	return nil
}

// manage registers the process and starts its sole waiter with m.mu held.
func (m *BackgroundShells) manage(scope conversation.ShellJobScope, name string, process backgroundProcess) *activeShellJob {
	job := &activeShellJob{
		id: generatedid.New(generatedid.Job), scope: scope, name: name, process: process, done: make(chan struct{}),
		cleaned: make(chan struct{}),
	}
	m.foreground[job] = struct{}{}
	go func() {
		result := process.wait()
		m.mu.Lock()
		job.cleaning = true
		// Service cancellation can precede the Close callback.
		kill := m.closed || m.lifetime.Err() != nil || job.handoff || job.stopping || result.err != nil
		m.mu.Unlock()
		// Output writes and startup progress can block independently of cleanup.
		process.reapGuard(kill)
		job.result = result
		close(job.cleaned)
	}()
	return job
}

func (m *BackgroundShells) awaitHandoff(ctx context.Context, canHandoff func() bool, job *activeShellJob, changed <-chan struct{}, threshold <-chan time.Time) (any, error) {
	unwatch := context.AfterFunc(ctx, func() { m.stopForeground(job) })
	defer unwatch()
	defer func() {
		m.mu.Lock()
		if !job.promoted {
			delete(m.foreground, job)
			close(job.done)
		}
		m.mu.Unlock()
	}()

	select {
	case <-threshold:
		id, err := m.admit(ctx, canHandoff, job)
		if id != "" {
			servicelog.Debug(ctx, "shell job handed to background", zap.String("job_id", id))
			// Startup is enqueued before any completion can be persisted or
			// wake the topic. It is still best-effort Telegram progress.
			reportCommittedActivity(ctx, activityShellHandoff, conversation.ShellJobProgressName(job.name))
			go m.track(id, job, changed)
			return shellStartResult{ID: id, State: conversation.ShellRunning}, nil
		}
		if err != nil {
			m.stopForeground(job)
			<-job.cleaned
			servicelog.Debug(ctx, "shell process finished without handoff", shellJobFields(job.id, job.result.job, job.result.err)...)
			return nil, err
		}
		// If the command already exited, wait for its result.
	case <-job.cleaned:
		return m.syncResult(ctx, job)
	}
	<-job.cleaned
	return m.syncResult(ctx, job)
}

func (m *BackgroundShells) stopForeground(job *activeShellJob) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, live := m.foreground[job]; live {
		job.stop()
	}
}

func (m *BackgroundShells) syncResult(ctx context.Context, job *activeShellJob) (any, error) {
	servicelog.Debug(ctx, "shell process completed in foreground", shellJobFields(job.id, job.result.job, job.result.err)...)
	m.mu.Lock()
	interrupted, closed := job.interrupted, m.closed
	m.mu.Unlock()
	if interrupted != "" {
		return nil, fmt.Errorf("shell execution interrupted (%s)", interrupted)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if closed || m.lifetime.Err() != nil {
		return nil, errors.New("background shell service is stopping")
	}
	return job.result.syncResult()
}

// admit persists the job before moving its slot from foreground to active.
// From this point the waiter uses background cleanup even if the handoff loses
// a race to interruption.
func (m *BackgroundShells) admit(ctx context.Context, canHandoff func() bool, job *activeShellJob) (string, error) {
	eligible := canHandoff()
	m.mu.Lock()
	select {
	case <-job.process.exited():
		m.mu.Unlock()
		return "", nil
	default:
	}
	if err := m.launchAllowed(ctx, job.scope.Key); err != nil {
		m.mu.Unlock()
		return "", err
	}
	if !eligible {
		m.mu.Unlock()
		return "", m.executionUnavailable()
	}
	job.handoff = true
	m.mu.Unlock()

	id := job.id
	// Give a committed reservation a terminal state even when the tool or
	// service is canceled during the write.
	reservation, cancel := context.WithTimeout(context.WithoutCancel(ctx), shellJobWriteTimeout)
	created, err := m.store.CreateShellJob(reservation, job.scope, id, job.name)
	cancel()
	servicelog.Debug(ctx, "shell job reservation finished", zap.String("job_id", id), zap.Bool("saved", created && err == nil), zap.Error(err))
	eligible = canHandoff()
	m.mu.Lock()
	if m.feishu {
		eligible = eligible && canHandoff()
	}
	launchErr := m.launchAllowed(ctx, job.scope.Key)
	interrupted := job.interrupted
	if created && err == nil && launchErr == nil && interrupted == "" && eligible {
		job.promoted = true
		delete(m.foreground, job)
		m.active[id] = job
		m.mu.Unlock()
		return id, nil
	}
	job.stop()
	m.mu.Unlock()

	if err != nil {
		return "", errShellJobsUnavailable
	}
	if !created {
		return "", errors.New("shell session has changed")
	}
	<-job.cleaned
	state := interrupted
	if state == "" {
		state = conversation.ShellLaunchFailed
		if m.lifetime.Err() != nil {
			state = conversation.ShellInterruptedRestart
		}
	}
	if err := m.save(job.scope, conversation.ShellJob{ID: id, State: state}); err != nil {
		m.logger.Warn("Background shell reservation state write failed", zap.String("job_id", id), zap.Error(err))
	}
	return "", errors.New("shell handoff canceled")
}

func (m *BackgroundShells) watchShellExits(scope conversation.ShellJobScope, seen shellExitWakes) (chan struct{}, func()) {
	wake := make(chan struct{})
	m.mu.Lock()
	if m.queryWakes[scope] == nil {
		m.queryWakes[scope] = make(map[chan struct{}]shellExitWakes)
	}
	m.queryWakes[scope][wake] = seen
	m.mu.Unlock()
	return wake, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.removeShellExitWatch(scope, wake)
	}
}

// removeShellExitWatch and wakeShellQuery are called with m.mu held.
func (m *BackgroundShells) removeShellExitWatch(scope conversation.ShellJobScope, wake chan struct{}) {
	delete(m.queryWakes[scope], wake)
	if len(m.queryWakes[scope]) == 0 {
		delete(m.queryWakes, scope)
	}
}

func (m *BackgroundShells) wakeShellQuery(scope conversation.ShellJobScope, wake chan struct{}, id string) bool {
	seen, watching := m.queryWakes[scope][wake]
	if _, alreadyWoke := seen[id]; !watching || alreadyWoke {
		return false
	}
	seen[id] = struct{}{}
	close(wake)
	m.removeShellExitWatch(scope, wake)
	return true
}

func (m *BackgroundShells) queryWithStatus(ctx context.Context, scope conversation.ShellJobScope, seen shellExitWakes, status func(context.Context) (conversation.ShellJob, <-chan struct{}, error)) (conversation.ShellJob, error) {
	// Register before the first snapshot so an exit during that read cannot be missed.
	scopeDone, unwatch := m.watchShellExits(scope, seen)
	defer unwatch()
	job, done, err := status(ctx)
	if ctx.Err() != nil {
		return conversation.ShellJob{}, errors.New("tool call canceled")
	}
	if err != nil {
		return job, err
	}
	if done == nil {
		return job, nil
	}

	delay := shellQueryWait
	if override, ok := m.lifetime.Value(shellQueryWaitKey{}).(time.Duration); ok {
		delay = min(delay, override)
	}
	waitCtx, cancel := context.WithTimeout(ctx, delay)
	defer cancel()
	observer, _ := ctx.Value(turnInputObserverKey{}).(turnInputObserver)
	observe := observer.wait
	if store, ok := m.store.(interface {
		PendingShellExits(context.Context, conversation.ShellJobScope, int) ([]conversation.ShellCompletion, error)
	}); ok {
		observe = func(ctx context.Context) WaitReason {
			m.mu.Lock()
			// A page one larger than the seen set cannot hide an unseen ID.
			limit := len(seen) + 1
			m.mu.Unlock()
			if pending, err := store.PendingShellExits(ctx, scope, limit); err == nil && ctx.Err() == nil {
				m.mu.Lock()
				for _, event := range pending {
					if m.wakeShellQuery(scope, scopeDone, event.ID) {
						m.mu.Unlock()
						return ""
					}
				}
				m.mu.Unlock()
			}
			if observer.wait != nil {
				return observer.wait(ctx)
			}
			<-ctx.Done()
			return ""
		}
	}
	reason := waitForShellQuery(waitCtx, done, scopeDone, observe)
	if ctx.Err() == nil && (reason == WaitFollowUp || reason == WaitTicker) && observer.resume != nil {
		observer.resume(reason)
	}
	if ctx.Err() == nil {
		job, _, err = status(ctx)
		if ctx.Err() == nil {
			return job, err
		}
	}
	return conversation.ShellJob{}, errors.New("tool call canceled")
}

var errQueryInputReady = errors.New("shell query input ready")

func waitForShellQuery(ctx context.Context, done, scopeDone <-chan struct{}, observe func(context.Context) WaitReason) WaitReason {
	if observe == nil {
		select {
		case <-done:
		case <-scopeDone:
		case <-ctx.Done():
		}
		return ""
	}

	select {
	case <-done:
		return ""
	case <-scopeDone:
		return ""
	case <-ctx.Done():
		return ""
	default:
	}
	// Keep queue inspection and its resume callback on the turn worker.
	// The bridge only interrupts the observer when a shell job finishes.
	waitCtx, stop := context.WithCancelCause(ctx)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-done:
		case <-scopeDone:
		case <-waitCtx.Done():
			return
		}
		stop(nil)
	}()
	reason := observe(waitCtx)
	select {
	case <-done:
		stop(nil)
	case <-scopeDone:
		stop(nil)
	default:
		if reason != "" {
			stop(errQueryInputReady)
		}
	}
	stop(nil)
	<-joined
	if context.Cause(waitCtx) == errQueryInputReady {
		return reason
	}
	return ""
}

func (m *BackgroundShells) status(ctx context.Context, scope conversation.ShellJobScope, id string) (conversation.ShellJob, <-chan struct{}, error) {
	return m.statusWithRead(ctx, scope, id, func(ctx context.Context, id string) (conversation.ShellJob, error) {
		return m.store.ReadShellJob(ctx, scope, id)
	})
}

func (m *BackgroundShells) statusWithRead(ctx context.Context, scope conversation.ShellJobScope, id string,
	read func(context.Context, string) (conversation.ShellJob, error)) (conversation.ShellJob, <-chan struct{}, error) {
	if !generatedid.ValidJob(id) {
		return conversation.ShellJob{}, nil, conversation.ErrShellJobNotFound
	}
	m.mu.Lock()
	if m.resetting[scope.Key] {
		m.mu.Unlock()
		return conversation.ShellJob{}, nil, conversation.ErrShellJobNotFound
	}
	active := m.active[id]
	tracked := active != nil && active.scope == scope
	m.mu.Unlock()
	job, err := read(ctx, id)
	if errors.Is(err, conversation.ErrShellJobNotFound) {
		return conversation.ShellJob{}, nil, err
	}
	if err != nil {
		return conversation.ShellJob{}, nil, errShellJobsUnavailable
	}
	if job.State == conversation.ShellRunning {
		if !tracked {
			return conversation.ShellJob{}, nil, errShellJobsUnavailable
		}
		job.ShellJobOutput, job.LastLines = active.process.liveOutput()
		return job, active.done, nil
	}
	return job, nil, nil
}

func (m *BackgroundShells) track(id string, job *activeShellJob, changed <-chan struct{}) {
	reported := false
	for {
		select {
		case <-changed:
			result := conversation.ShellJob{ID: id, State: conversation.ShellRunning, ShellJobOutput: job.process.output()}
			if err := m.save(job.scope, result); err != nil && !reported {
				m.logger.Warn("Background shell output write failed", zap.String("job_id", id), zap.Error(err))
				reported = true
			}
		case <-job.cleaned:
			m.finish(id, job, job.result.job)
			return
		}
	}
}

func shellJobFields(id string, job conversation.ShellJob, err error) []zap.Field {
	return []zap.Field{zap.String("job_id", id), zap.String("state", string(job.State)), zap.Intp("exit_code", job.ExitCode), zap.Error(err)}
}

func (m *BackgroundShells) finish(id string, job *activeShellJob, result conversation.ShellJob) {
	fields := shellJobFields(id, result, job.result.err)
	if at := job.result.exitObservedAt; !at.IsZero() {
		fields = append(fields, zap.Time("exit_observed_at", at))
	}
	m.logger.Debug("background shell process finished", fields...)
	m.mu.Lock()
	job.finished = true
	if job.interrupted != "" {
		result.State = job.interrupted
	}
	m.mu.Unlock()

	result.ID = id
	signalExit := result.State == conversation.ShellExited
	var queued bool
	var err error
	if signalExit {
		queued, err = m.recordExit(job.scope, result)
	} else {
		err = m.save(job.scope, result)
	}
	outcome := "saved"
	switch {
	case err != nil:
		outcome = "failed"
		m.logger.Warn("Background shell final state write failed", shellJobFields(id, result, err)...)
	case signalExit && !queued:
		outcome = "no_exit_queued"
	case result.State == conversation.ShellInterruptedReset:
		outcome = "already_reset"
	}
	m.logger.Debug("background shell result persistence finished", append(shellJobFields(id, result, err),
		zap.String("outcome", outcome), zap.Bool("exit_queued", queued))...)
	if queued && err == nil && m.wake != nil && m.lifetime.Err() == nil {
		// Queries can read the saved state while the transport is notified.
		m.mu.Lock()
		m.signalShellExits(job.scope, id)
		m.mu.Unlock()
		m.logger.Debug("background shell wake requested", zap.String("job_id", id), zap.String("route", "immediate"))
		m.wake(job.scope.Key)
		signalExit = false
	} else if queued && err == nil {
		reason := "scheduled_poll"
		if m.lifetime.Err() != nil {
			reason = "service_stopping"
		}
		m.logger.Debug("background shell wake deferred", zap.String("job_id", id), zap.String("reason", reason))
	}
	m.mu.Lock()
	delete(m.active, id)
	close(job.done)
	if signalExit {
		m.signalShellExits(job.scope, id)
	}
	m.mu.Unlock()
}

// signalShellExits is called with m.mu held.
func (m *BackgroundShells) signalShellExits(scope conversation.ShellJobScope, id string) {
	for wake := range m.queryWakes[scope] {
		m.wakeShellQuery(scope, wake, id)
	}
}

func (m *BackgroundShells) recordExit(scope conversation.ShellJobScope, job conversation.ShellJob) (bool, error) {
	if store, ok := m.store.(interface {
		RecordShellExit(context.Context, conversation.ShellJobScope, conversation.ShellJob) (bool, error)
	}); ok {
		ctx, cancel := context.WithTimeout(context.Background(), shellJobWriteTimeout)
		defer cancel()
		return store.RecordShellExit(servicelog.WithLogger(ctx, m.logger), scope, job)
	}
	return false, m.save(scope, job)
}

func (m *BackgroundShells) save(scope conversation.ShellJobScope, job conversation.ShellJob) error {
	ctx, cancel := context.WithTimeout(context.Background(), shellJobWriteTimeout)
	defer cancel()
	return m.store.SaveShellJob(ctx, scope, job)
}

// ResetTopic blocks shell admission for the topic until its context reset has
// committed and the old processes have stopped. A failed reset leaves them live.
func (m *BackgroundShells) ResetTopic(ctx context.Context, key conversation.Key, reset func(context.Context) error) error {
	m.mu.Lock()
	if m.resetting[key] {
		m.mu.Unlock()
		return errors.New("shell session is already resetting")
	}
	m.resetting[key] = true
	m.resetEpoch[key]++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.resetting, key)
		m.mu.Unlock()
	}()
	if err := reset(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	done := m.interruptLocked(&key, conversation.ShellInterruptedReset)
	m.mu.Unlock()
	waitForShellJobs(done)
	return nil
}

// Close stops and joins managed processes, including pending handoffs.
func (m *BackgroundShells) Close() {
	m.mu.Lock()
	m.closed = true
	done := m.interruptLocked(nil, conversation.ShellInterruptedRestart)
	m.mu.Unlock()
	waitForShellJobs(done)
}

// interruptLocked marks and signals matching jobs with m.mu held.
func (m *BackgroundShells) interruptLocked(key *conversation.Key, state conversation.ShellJobState) []chan struct{} {
	var done []chan struct{}
	interrupt := func(job *activeShellJob) {
		if key != nil && job.scope.Key != *key {
			return
		}
		if !job.finished && job.interrupted == "" {
			job.interrupted = state
			job.stop()
		}
		done = append(done, job.done)
	}
	for job := range m.foreground {
		interrupt(job)
	}
	for _, job := range m.active {
		interrupt(job)
	}
	return done
}

func waitForShellJobs(done []chan struct{}) {
	for _, ch := range done {
		<-ch
	}
}
