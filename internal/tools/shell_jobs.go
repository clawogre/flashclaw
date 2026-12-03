package tools

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

const (
	maxBackgroundShells  = 8
	shellJobWriteTimeout = 5 * time.Second
)

var errShellJobsUnavailable = errors.New("shell job state is unavailable")

var startShell = Definition{
	Name:        "start_shell",
	Description: "Start one explicit Bash command in the background for this Telegram session and return its job ID immediately. Give it a short, non-sensitive name for Telegram progress. Uses the same workspace, login startup and permissions as run_shell. Use for a direct Telegram request for background work or for already authorized work in a live timer-only or shell completion-only turn.",
	Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"required":["command","name"],"properties":{"command":{"type":"string","minLength":1},"name":{"type":"string","minLength":1,"maxLength":20,"description":"A nonblank, single-line job name without control characters."}}}`),
}

var shellStatus = Definition{
	Name:        "shell_status",
	Description: "Get the current state, exit code when available, and bounded stdout and stderr of an existing background shell job in this Telegram session. Use the ID from start_shell or a shell completion event.",
	Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"required":["id"],"properties":{"id":{"type":"string","pattern":"^[A-Z2-7]{26,}$"}}}`),
}

type StartShellArgs struct {
	Command string `json:"command"`
	Name    string `json:"name"`
}

type shellStartResult struct {
	ID    string                     `json:"id"`
	State conversation.ShellJobState `json:"state"`
}

type backgroundProcess interface {
	output() conversation.ShellJobOutput
	wait() conversation.ShellJob
	stop()
}

type activeShellJob struct {
	scope       conversation.ShellJobScope
	process     backgroundProcess
	name        string
	done        chan struct{}
	interrupted conversation.ShellJobState
	finished    bool
}

// BackgroundShells owns the live jobs of one Telegram service. The mutex
// serializes admission, interruption and completion; no wait for a process
// holds it.
type BackgroundShells struct {
	lifetime  context.Context
	store     conversation.ShellJobStore
	chatIDs   map[int64]struct{}
	workspace string
	logger    *zap.Logger
	wake      func(conversation.Key)

	mu        sync.Mutex
	active    map[string]*activeShellJob
	resetting map[conversation.Key]bool
	closed    bool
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
	m := &BackgroundShells{
		lifetime: ctx, store: store, chatIDs: make(map[int64]struct{}, len(chatIDs)), workspace: workspace, logger: logger, wake: wake,
		active: make(map[string]*activeShellJob), resetting: make(map[conversation.Key]bool),
	}
	for _, chatID := range chatIDs {
		m.chatIDs[chatID] = struct{}{}
	}
	context.AfterFunc(ctx, m.Close)
	return m, nil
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
func (m *BackgroundShells) WithTools(ctx context.Context, scope conversation.ShellJobScope, canStart func() bool) context.Context {
	if _, allowed := m.chatIDs[scope.ChatID]; !allowed {
		return ctx
	}
	ctx = withTurnTool(ctx, turnTool{def: shellStatus, execute: func(ctx context.Context, args string) TurnResult {
		type input struct {
			ID string `json:"id"`
		}
		return TurnResult{Output: invoke(args, func(a input) (any, error) {
			job, err := m.status(ctx, scope, a.ID)
			if err == nil {
				reportActivity(ctx, shellStatus.Name, conversation.ShellJobDisplayName(job.Name))
			}
			return job, err
		})}
	}})
	if canStart == nil || !canStart() {
		return ctx
	}
	return withTurnTool(ctx, turnTool{def: startShell, execute: func(ctx context.Context, args string) TurnResult {
		return TurnResult{Output: invoke(args, func(a StartShellArgs) (any, error) {
			if !canStart() {
				return nil, errors.New("starting a shell job is unavailable in this Telegram turn; continue without a new background job")
			}
			if strings.TrimSpace(a.Command) == "" {
				return nil, errors.New("command is required")
			}
			if !conversation.ValidShellJobName(a.Name) {
				return nil, errors.New("name must be one nonblank line of at most 20 characters without control characters")
			}
			reportActivity(ctx, startShell.Name, a.Name)
			return m.start(ctx, scope, a.Command, a.Name)
		})}
	}})
}

func (m *BackgroundShells) start(ctx context.Context, scope conversation.ShellJobScope, command, name string) (shellStartResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return shellStartResult{}, err
	}
	if m.closed || m.lifetime.Err() != nil {
		return shellStartResult{}, errors.New("background shell service is stopping")
	}
	if m.resetting[scope.Key] {
		return shellStartResult{}, errors.New("shell session is resetting")
	}
	if len(m.active) >= maxBackgroundShells {
		return shellStartResult{}, fmt.Errorf("background shell limit reached (%d active jobs)", maxBackgroundShells)
	}

	id := rand.Text()
	created, err := m.store.CreateShellJob(ctx, scope, id, name)
	if err != nil {
		return shellStartResult{}, errShellJobsUnavailable
	}
	if !created {
		return shellStartResult{}, errors.New("shell session has changed")
	}
	state := conversation.ShellLaunchFailed
	if m.lifetime.Err() != nil {
		state = conversation.ShellInterruptedRestart
	} else if ctx.Err() == nil {
		changed := make(chan struct{}, 1)
		process, err := startBackgroundProcess(m.workspace, command, changed)
		if err == nil {
			job := &activeShellJob{scope: scope, name: name, process: process, done: make(chan struct{})}
			m.active[id] = job
			go m.track(id, job, changed)
			return shellStartResult{ID: id, State: conversation.ShellRunning}, nil
		}
	}

	if err := m.save(scope, conversation.ShellJob{ID: id, State: state}); err != nil {
		m.logger.Warn("Background shell launch state write failed")
	}
	return shellStartResult{ID: id, State: state}, nil
}

func (m *BackgroundShells) status(ctx context.Context, scope conversation.ShellJobScope, id string) (conversation.ShellJob, error) {
	if len(id) < 26 {
		return conversation.ShellJob{}, conversation.ErrShellJobNotFound
	}
	m.mu.Lock()
	if m.resetting[scope.Key] {
		m.mu.Unlock()
		return conversation.ShellJob{}, conversation.ErrShellJobNotFound
	}
	active := m.active[id]
	tracked := active != nil && active.scope == scope
	// Once wait has returned, prefer SQLite. Its exit can already have been
	// claimed while this entry is still in the active map.
	if tracked && !active.finished {
		output := active.process.output()
		m.mu.Unlock()
		return conversation.ShellJob{ID: id, Name: active.name, State: conversation.ShellRunning, ShellJobOutput: output}, nil
	}
	m.mu.Unlock()
	job, err := m.store.ReadShellJob(ctx, scope, id)
	if errors.Is(err, conversation.ErrShellJobNotFound) {
		return conversation.ShellJob{}, err
	}
	if err != nil {
		return conversation.ShellJob{}, errShellJobsUnavailable
	}
	if job.State == conversation.ShellRunning {
		if !tracked {
			return conversation.ShellJob{}, errShellJobsUnavailable
		}
		job.ShellJobOutput = active.process.output()
	}
	return job, nil
}

func (m *BackgroundShells) track(id string, job *activeShellJob, changed <-chan struct{}) {
	waited := make(chan conversation.ShellJob, 1)
	go func() { waited <- job.process.wait() }()
	reported := false
	for {
		select {
		case <-changed:
			result := conversation.ShellJob{ID: id, State: conversation.ShellRunning, ShellJobOutput: job.process.output()}
			if err := m.save(job.scope, result); err != nil && !reported {
				m.logger.Warn("Background shell output write failed")
				reported = true
			}
		case result := <-waited:
			m.finish(id, job, result)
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
	if store, ok := m.store.(conversation.ShellCompletionStore); ok && job.State == conversation.ShellExited {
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
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.resetting, key)
		m.mu.Unlock()
	}()
	if err := reset(ctx); err != nil {
		return err
	}
	m.interrupt(&key, conversation.ShellInterruptedReset)
	return nil
}

// Close stops all process groups and waits for their final state writes.
func (m *BackgroundShells) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.interrupt(nil, conversation.ShellInterruptedRestart)
}

func (m *BackgroundShells) interrupt(key *conversation.Key, state conversation.ShellJobState) {
	m.mu.Lock()
	var done []chan struct{}
	for _, job := range m.active {
		if key != nil && job.scope.Key != *key {
			continue
		}
		if !job.finished && job.interrupted == "" {
			job.interrupted = state
			job.process.stop()
		}
		done = append(done, job.done)
	}
	m.mu.Unlock()
	for _, ch := range done {
		<-ch
	}
}
