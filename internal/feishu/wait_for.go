package feishu

import (
	"context"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

const maxWaitFollowUps = 8

func (in incoming) followUpText() bool {
	return !in.image && in.text != "" && (in.group || in.privateAuthorized)
}

func (work laneWork) followUpText() bool {
	return work.timer == nil && work.message.followUpText()
}

// The worker owns the head throughout the turn. Admission can only append,
// so the source can take the observed head at the next provider checkpoint.
func (turn queuedTurnContext) withWait(ctx context.Context, scope sqlite.FeishuScope) context.Context {
	if turn.inbox == nil || turn.scope != scope {
		return ctx
	}
	q, l := turn.inbox, turn.lane
	ready := false
	// Provider tool dispatch and source calls are serial within a reply.
	ctx = conversation.WithFollowUpSource(ctx, func() ([]string, error) {
		if !ready {
			return nil, nil
		}
		ready = false
		q.mu.Lock()
		defer q.mu.Unlock()
		if err := turn.Err(); err != nil {
			return nil, err
		}
		in := l.pop().message
		q.pending--
		l.consumed = append(l.consumed, in.id)
		return []string{in.text}, nil
	})
	return tools.WithFeishuWait(ctx, func(waitCtx context.Context) bool {
		if ready || len(l.consumed) == maxWaitFollowUps {
			<-waitCtx.Done()
			return false
		}
		for waitCtx.Err() == nil {
			q.mu.Lock()
			eligible := len(l.waiting) > 0 && l.waiting[0].followUpText()
			q.mu.Unlock()
			if eligible {
				return true
			}
			select {
			case <-waitCtx.Done():
			case <-l.arrived:
			}
		}
		return false
	}, func() { ready = true })
}
