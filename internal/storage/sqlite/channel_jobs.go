package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/db"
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
	origin := conversation.PersistedToolTurn(ctx, scope.Key)
	err = h.store.startJob(ctx, h.scope, scope.Generation, id, name, origin)
	if errors.Is(err, ErrConflict) {
		return false, nil
	}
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
		if err := validateShellJobOutput(job.Stdout, job.Stderr); err != nil {
			return err
		}
		return h.store.queries.SaveRunningJobOutput(ctx, db.SaveRunningJobOutputParams{
			Stdout: job.Stdout, Stderr: job.Stderr, Truncated: sqliteBool(job.Truncated),
			ConversationID: h.scope.id, Generation: scope.Generation, JobID: job.ID,
		})
	}
	return h.store.FinishJob(ctx, h.scope, scope.Generation, job)
}

func (j *ChannelJobs) RecordShellExit(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) (bool, error) {
	err := j.SaveShellJob(ctx, scope, job)
	if errors.Is(err, ErrConflict) {
		generation, readErr := j.ShellGeneration(ctx, scope.Key)
		if readErr == nil && scope.Generation != generation {
			servicelog.Debug(ctx, "background shell result persistence skipped", zap.String("job_id", job.ID),
				zap.String("reason", "generation_changed"), zap.Int64("job_generation", scope.Generation), zap.Int64("current_generation", generation))
			return false, nil
		}
	}
	return err == nil, err
}

// PendingShellExits reads unclaimed exits in this bound generation without delivering them.
func (j *ChannelJobs) PendingShellExits(ctx context.Context, scope conversation.ShellJobScope, limit int) ([]conversation.ShellCompletion, error) {
	h, err := j.history(ctx, scope.Key)
	if err != nil {
		return nil, err
	}
	if err := h.store.check(h.scope); err != nil {
		return nil, err
	}
	return shellEvents(ctx, h.store.queries, h.scope.id, scope.Generation, limit)
}

func (h *TextHistory) ClaimShellExits(ctx context.Context, scope conversation.ShellJobScope, id int64, limit int) (int64, []conversation.ShellCompletion, error) {
	if err := h.check(ctx, scope.Key); err != nil {
		return 0, nil, err
	}
	return h.store.ClaimJobExits(ctx, h.scope, EventTarget{
		TurnID: id, Generation: scope.Generation, MemoryExcluded: h.excluded, Now: time.Now(),
	}, limit)
}

// ClaimedShellOrigin resolves a claimed job back to the turn which started it.
// Old jobs and jobs started outside a persisted turn have no source row.
func (h *TextHistory) ClaimedShellOrigin(ctx context.Context, scope conversation.ShellJobScope, jobID string) (int64, error) {
	if err := h.check(ctx, scope.Key); err != nil {
		return 0, err
	}
	id, err := h.store.readQueries.GetClaimedShellOrigin(ctx, db.GetClaimedShellOriginParams{
		ConversationID: h.scope.id, Generation: scope.Generation, JobID: jobID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, conversation.ErrShellJobNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("read claimed shell origin: %w", err)
	}
	return id, nil
}

func (s *Store) hasJobExits(ctx context.Context, scope Scope) (bool, error) {
	pending, err := s.queries.HasJobExits(ctx, scope.id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return pending != 0, err
}
