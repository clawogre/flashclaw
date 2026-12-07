package single

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"flashclaw/internal/conversation"
)

// ChannelJobs retains the verified bindings needed by live process callbacks.
// A native key or a job ID alone cannot register a binding.
type ChannelJobs struct {
	histories sync.Map
}

func (j *ChannelJobs) Bind(session *ChannelSession) {
	j.histories.Store(session.Key, session.History)
}

func (j *ChannelJobs) history(ctx context.Context, key conversation.Key) (*TextHistory, error) {
	value, ok := j.histories.Load(key)
	if !ok {
		return nil, conversation.ErrShellJobNotFound
	}
	h := value.(*TextHistory)
	return h, h.check(ctx, key)
}

func (h *TextHistory) ShellGeneration(ctx context.Context, key conversation.Key) (int64, error) {
	if err := h.check(ctx, key); err != nil {
		return 0, err
	}
	settings, err := h.store.Settings(ctx, h.scope)
	return settings.Generation, err
}

func (j *ChannelJobs) ShellGeneration(ctx context.Context, key conversation.Key) (int64, error) {
	h, err := j.history(ctx, key)
	if err != nil {
		return 0, err
	}
	return h.ShellGeneration(ctx, key)
}

func (j *ChannelJobs) CreateShellJob(ctx context.Context, scope conversation.ShellJobScope, id, name string) (bool, error) {
	h, err := j.history(ctx, scope.Key)
	if err != nil {
		return false, err
	}
	err = h.store.StartJob(ctx, h.scope, scope.Generation, id, name)
	return err == nil, err
}

func (h *TextHistory) ReadShellJob(ctx context.Context, scope conversation.ShellJobScope, id string) (conversation.ShellJob, error) {
	if err := h.check(ctx, scope.Key); err != nil {
		return conversation.ShellJob{}, err
	}
	return h.store.readJob(ctx, h.scope, &scope.Generation, id)
}

func (j *ChannelJobs) ReadShellJob(ctx context.Context, scope conversation.ShellJobScope, id string) (conversation.ShellJob, error) {
	h, err := j.history(ctx, scope.Key)
	if err != nil {
		return conversation.ShellJob{}, err
	}
	return h.ReadShellJob(ctx, scope, id)
}

func (j *ChannelJobs) SaveShellJob(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) error {
	h, err := j.history(ctx, scope.Key)
	if err != nil {
		return err
	}
	if job.State == conversation.ShellInterruptedReset {
		// Reset has already changed the state and cleared delivery atomically.
		return nil
	}
	if job.State == conversation.ShellRunning {
		_, err := h.store.db.ExecContext(ctx, `UPDATE shell_jobs
			SET stdout=CAST(? AS BLOB),stderr=CAST(? AS BLOB),truncated=?
			WHERE conversation_id=? AND generation=? AND job_id=? AND state='running'`,
			job.Stdout, job.Stderr, job.Truncated, h.scope.id, scope.Generation, job.ID)
		return err
	}
	return h.store.FinishJob(ctx, h.scope, scope.Generation, job)
}

func (j *ChannelJobs) RecordShellExit(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) (bool, error) {
	err := j.SaveShellJob(ctx, scope, job)
	if errors.Is(err, ErrConflict) {
		generation, readErr := j.ShellGeneration(ctx, scope.Key)
		if readErr == nil && scope.Generation != generation {
			return false, nil
		}
	}
	return err == nil, err
}

func (h *TextHistory) ClaimShellExits(ctx context.Context, scope conversation.ShellJobScope, id int64, limit int) (int64, []conversation.ShellCompletion, error) {
	if err := h.check(ctx, scope.Key); err != nil {
		return 0, nil, err
	}
	return h.store.ClaimJobExits(ctx, h.scope, EventTarget{
		TurnID: id, Generation: scope.Generation, MemoryExcluded: h.excluded, Now: time.Now(),
	}, limit)
}

func (s *Store) hasJobExits(ctx context.Context, scope Scope) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
		WHERE j.conversation_id=? AND j.completion_pending=1)`, scope.id).Scan(&pending)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return pending, err
}
