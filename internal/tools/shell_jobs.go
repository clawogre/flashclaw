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
)

const (
	maxBackgroundShells  = 8
	shellQueryWait       = 8 * time.Second
	shellJobWriteTimeout = 5 * time.Second
)

var errShellJobsUnavailable = errors.New("shell job state is unavailable")

var queryShell = Definition{
	Name:        "query_shell",
	Description: "Get the state, exit code when available, and bounded stdout and stderr of an existing background shell job in this Telegram session. If it is running, wait up to 8 seconds for completion before returning the latest state and output. Use the ID from exec_shell or a shell completion event.",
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
	exited() <-chan struct{}
	wait() shellWaitResult
	reapGuard(kill bool)
	stop()
}

type activeShellJob struct {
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

	mu           sync.Mutex
	active       map[string]*activeShellJob
	foreground   map[*activeShellJob]struct{}
	reservations int
	resetEpoch   map[conversation.Key]uint64
	resetting    map[conversation.Key]bool
	closed       bool
}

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

func NewBackgroundShells(ctx context.Context, store conversation.ShellJobStore, chatIDs []int64, workspace string, logger *zap.Logger, wake func(conversation.Key)) (*BackgroundShells, error) {
	recovery, cancel := context.WithTimeout(ctx, shellJobWriteTimeout)
	defer cancel()
	// Closing the previous instance's pipes tells its guards to stop their groups.
	// Recovery only changes persisted state, with no saved command or PID.
	for _, chatID := range chatIDs {
		if err := store.InterruptShellJobs(recovery, chatID); err != nil {
			return nil, fmt.Errorf("recover background shell jobs: %w", err)
		}
	}
	m := newBackgroundShells(ctx, store, workspace, logger, wake)
	m.chatIDs = make(map[int64]struct{}, len(chatIDs))
	for _, chatID := range chatIDs {
		m.chatIDs[chatID] = struct{}{}
	}
	context.AfterFunc(ctx, m.Close)
	return m, nil
}

// NewFeishuBackgroundShells leaves recovery to the exact mapping's recovery
// gate. Recovering by chat ID 0 would affect unrelated Feishu mappings.
func NewFeishuBackgroundShells(ctx context.Context, store conversation.ShellJobStore, workspace string, logger *zap.Logger) *BackgroundShells {
	m := newBackgroundShells(ctx, store, workspace, logger, nil)
	m.feishu = true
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

// WithTools binds job access to the turn's original persisted generation.
func (m *BackgroundShells) WithTools(ctx context.Context, scope conversation.ShellJobScope, canHandoff func() bool) context.Context {
	if _, allowed := m.chatIDs[scope.ChatID]; !allowed {
		return ctx
	}
	ctx = withShellQuery(ctx, queryShell, func(ctx context.Context, id string) (conversation.ShellJob, error) {
		return m.query(ctx, scope, id)
	})
	// A bound event-only turn has no workspace fallback. In a regular turn
	// with no background capability, leave the synchronous registry in charge.
	if canHandoff == nil || !canHandoff() {
		return ctx
	}
	return withTurnTool(ctx, turnTool{def: execShellDefinition, available: canHandoff, execute: func(ctx context.Context, args string) TurnResult {
		return TurnResult{Output: invoke(args, func(a ShellArgs) (any, error) {
			return m.execute(ctx, scope, canHandoff, a)
		})}
	}})
}

// WithFeishuExecution binds execution, not live query, to a verified mapping and
// generation. authorized only reads in-memory state and is safe under the
// lifecycle lock. recoverMapping must be the process-owned mapping gate.
func (m *BackgroundShells) WithFeishuExecution(ctx context.Context, scope conversation.ShellJobScope, authorized func() bool, canBackground func() bool, recoverMapping func(context.Context) error) context.Context {
	if !m.feishu || scope.ChatID != 0 || scope.ThreadID >= 0 || ctx.Err() != nil || authorized == nil || !authorized() || recoverMapping == nil {
		return ctx
	}
	def := execShellDefinition
	def.Description = "Execute one authorized command with Bash login startup in the workspace, using the service account and its inherited HOME. Returns the exit code and bounded stdout and stderr, or a job ID if this turn permits handoff and the command is still running after 8 seconds. Report the ID and use query_shell to check the job in this Feishu session."
	return withTurnTool(ctx, turnTool{def: def, execute: func(ctx context.Context, args string) TurnResult {
		return TurnResult{Output: invoke(args, func(a ShellArgs) (any, error) {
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
			result, err := m.executeMode(ctx, scope, authorized, a, canBackground != nil && canBackground())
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
	def.Description = "Get the state, exit code when available, and bounded stdout and stderr of a background shell job in this Feishu session. If it is running, wait up to 8 seconds for completion before returning the latest state and output. Use the ID from exec_shell or a shell completion event."
	return withShellQuery(ctx, def, func(ctx context.Context, id string) (conversation.ShellJob, error) {
		return m.queryWithStatus(ctx, func(ctx context.Context) (conversation.ShellJob, <-chan struct{}, error) {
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
		return TurnResult{Output: invoke(args, func(a input) (any, error) {
			job, err := read(ctx, a.ID)
			if err == nil {
				reportActivity(ctx, queryShell.Name, conversation.ShellJobDisplayName(job.Name))
			}
			return job, err
		})}
	}})
}

func (m *BackgroundShells) execute(ctx context.Context, scope conversation.ShellJobScope, canHandoff func() bool, a ShellArgs) (any, error) {
	return m.executeMode(ctx, scope, canHandoff, a, true)
}

func (m *BackgroundShells) executeMode(ctx context.Context, scope conversation.ShellJobScope, allowed func() bool, a ShellArgs, background bool) (any, error) {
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
	if !background {
		return m.awaitHandoff(ctx, allowed, job, changed, nil)
	}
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
	// Progress can block. A stale Feishu turn must not start a new session's work.
	if m.feishu {
		if err := m.checkGeneration(ctx, scope); err != nil {
			return nil, err
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.resetEpoch[scope.Key] != epoch {
		return nil, errors.New("shell session has changed")
	}
	if err := m.launchAllowed(ctx, scope.Key); err != nil {
		return nil, err
	}
	// The final lifetime checks, spawn and registration share the reset and
	// shutdown gate. The process starter checks again before each spawn.
	process, err := startGuardedShell(m.workspace, command, changed, func() error {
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
		scope: scope, name: name, process: process, done: make(chan struct{}),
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
			// Startup is enqueued before any completion can be persisted or
			// wake the topic. It is still best-effort Telegram progress.
			reportCommittedActivity(ctx, activityShellHandoff, conversation.ShellJobDisplayName(job.name))
			go m.track(id, job, changed)
			return shellStartResult{ID: id, State: conversation.ShellRunning}, nil
		}
		if err != nil {
			m.stopForeground(job)
			<-job.cleaned
			return nil, err
		}
		// An observed exit or lost background eligibility stays synchronous.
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

// admit reserves background capacity before writing the job. The process stays
// registered as foreground until the reservation is confirmed under the
// lifecycle gate. From this point the waiter uses background cleanup even
// if the reservation loses a race to interruption.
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
		if m.feishu {
			return "", m.executionUnavailable()
		}
		return "", nil
	}
	if len(m.active)+m.reservations >= maxBackgroundShells {
		m.mu.Unlock()
		return "", fmt.Errorf("background shell limit reached (%d active jobs)", maxBackgroundShells)
	}
	job.handoff = true
	m.reservations++
	m.mu.Unlock()

	id := generatedid.New(generatedid.Job)
	// Give a committed reservation a terminal state even when the tool or
	// service is canceled during the write.
	reservation, cancel := context.WithTimeout(context.WithoutCancel(ctx), shellJobWriteTimeout)
	created, err := m.store.CreateShellJob(reservation, job.scope, id, job.name)
	cancel()
	eligible = canHandoff()
	m.mu.Lock()
	m.reservations--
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
		m.logger.Warn("Background shell reservation state write failed")
	}
	return "", errors.New("shell handoff canceled")
}

func (m *BackgroundShells) query(ctx context.Context, scope conversation.ShellJobScope, id string) (conversation.ShellJob, error) {
	return m.queryWithStatus(ctx, func(ctx context.Context) (conversation.ShellJob, <-chan struct{}, error) {
		return m.status(ctx, scope, id)
	})
}

func (m *BackgroundShells) queryWithStatus(ctx context.Context, status func(context.Context) (conversation.ShellJob, <-chan struct{}, error)) (conversation.ShellJob, error) {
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
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
	if ctx.Err() == nil {
		job, _, err = status(ctx)
		if ctx.Err() == nil {
			return job, err
		}
	}
	return conversation.ShellJob{}, errors.New("tool call canceled")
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
		job.ShellJobOutput = active.process.output()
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
				m.logger.Warn("Background shell output write failed")
				reported = true
			}
		case <-job.cleaned:
			m.finish(id, job, job.result.job)
			return
		}
	}
}

func (m *BackgroundShells) finish(id string, job *activeShellJob, result conversation.ShellJob) {
	m.mu.Lock()
	job.finished = true
	if job.interrupted != "" {
		result.State = job.interrupted
	}
	m.mu.Unlock()

	result.ID = id
	if err := m.save(job.scope, result); err != nil {
		m.logger.Warn("Background shell final state write failed")
	}
	m.mu.Lock()
	delete(m.active, id)
	close(job.done)
	m.mu.Unlock()
}

func (m *BackgroundShells) save(scope conversation.ShellJobScope, job conversation.ShellJob) error {
	ctx, cancel := context.WithTimeout(context.Background(), shellJobWriteTimeout)
	defer cancel()
	if store, ok := m.store.(interface {
		RecordShellExit(context.Context, conversation.ShellJobScope, conversation.ShellJob) (bool, error)
	}); ok && job.State == conversation.ShellExited {
		queued, err := store.RecordShellExit(ctx, scope, job)
		if err == nil && queued && m.wake != nil && m.lifetime.Err() == nil {
			m.wake(scope.Key)
		}
		return err
	}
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
