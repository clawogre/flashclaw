package telegram

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

type attachmentAttemptStore interface {
	ShellGeneration(context.Context, conversation.Key) (int64, error)
	ClaimTelegramArtifactAttempt(context.Context, conversation.ShellJobScope, []int64) error
}

type resumedAttachmentStore interface {
	attachmentAttemptStore
	HasOtherNewerAuthoredInput(context.Context, conversation.Key, int64, int64) (bool, error)
	LaterDeliveryInputs(context.Context, conversation.ShellJobScope, int64, int64) ([]conversation.LaterDeliveryInput, error)
	AuthoredInputsForTurn(context.Context, conversation.ShellJobScope, int64) ([]conversation.AuthoredInput, error)
}

const attachmentResumePartial = "⚠️ 已停止发送剩余附件：原交付条件发生变化。请以原话题已收到的文件为准。"

const attachmentResumePaused = "⚠️ 附件未发送：无法核实原交付条件，或同一任务已有投递尝试。若此前回执不明，请先检查原话题。"

var (
	errTelegramAttachmentScopeChanged = errors.New("attachment source changed before Telegram dispatch")
	errTelegramAttachmentClaim        = errors.New("attachment delivery not registered for Telegram dispatch")
	errTelegramReplyAccessChanged     = errors.New("reply access changed before Telegram dispatch")
)

type attachmentSendGuardKey struct{}

type attachmentSendGuard struct {
	review   *conversation.DeliveryReview
	verify   func(context.Context) bool
	claim    func(context.Context) error
	once     sync.Once
	claimErr error
}

type finalReplyAccessKey struct{}

// The first upload worker, not a caller still waiting in the outbox, claims
// the batch. Once the SDK is invoked, an inconclusive result cannot be replayed.
func (g *attachmentSendGuard) beforeUpload(ctx context.Context) error {
	if g.verify != nil && !g.verify(ctx) {
		return errTelegramAttachmentScopeChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.once.Do(func() { g.claimErr = g.claim(ctx) })
	if g.claimErr != nil {
		return errors.Join(errTelegramAttachmentClaim, g.claimErr)
	}
	return nil
}

func (q *topicInbox) hasPendingUserInput() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending.isUserInput() {
		return true
	}
	for _, item := range q.items {
		if item.isUserInput() {
			return true
		}
	}
	return false
}

func completionAttachments(ctx context.Context, queue *topicInbox, notice *shellCompletionNotice, completions *topicShellCompletions, owns func(context.Context) bool) ([]conversation.AuthoredInput, *attachmentSendGuard) {
	if completions == nil || !owns(ctx) {
		return nil, nil
	}
	store, ok := completions.store.(interface {
		resumedAttachmentStore
		ClaimedShellOrigin(context.Context, conversation.ShellJobScope, string) (int64, error)
	})
	if !ok {
		return nil, nil
	}
	origin, err := store.ClaimedShellOrigin(ctx, notice.scope, notice.event.ID)
	if err != nil || origin == 0 {
		return nil, nil
	}
	return originalAttachmentsReviewed(ctx, queue, store, notice.scope, origin, func(request context.Context) bool {
		if !owns(request) {
			return false
		}
		current, err := store.ClaimedShellOrigin(request, notice.scope, notice.event.ID)
		return err == nil && current == origin
	}, 0, nil, true)
}

func restartAttachments(ctx context.Context, queue *topicInbox, key conversation.Key, recovery recoveryWork) ([]conversation.AuthoredInput, *attachmentSendGuard) {
	origin, generation := recovery.state.ClaimedOrigin()
	completions := shellCompletionsIn(ctx)
	if origin == 0 || completions == nil || completions.key != key || recovery.authorized == nil {
		return nil, nil
	}
	store, ok := completions.store.(resumedAttachmentStore)
	if !ok {
		return nil, nil
	}
	return originalAttachments(ctx, queue, store, conversation.ShellJobScope{Key: key, Generation: generation}, origin, recovery.authorized)
}

func originalAttachments(ctx context.Context, queue *topicInbox, store resumedAttachmentStore, scope conversation.ShellJobScope, origin int64, authorize func(context.Context) bool) ([]conversation.AuthoredInput, *attachmentSendGuard) {
	return originalAttachmentsWithFollowUps(ctx, queue, store, scope, origin, authorize, 0, nil)
}

func restartFollowUpAttachments(ctx context.Context, queue *topicInbox, key conversation.Key, recovery recoveryWork, evaluated int64, saved []int64) *attachmentSendGuard {
	origin, generation := recovery.state.ClaimedOrigin()
	completions := shellCompletionsIn(ctx)
	if origin == 0 || evaluated <= origin || completions == nil || completions.key != key || recovery.authorized == nil {
		return nil
	}
	store, ok := completions.store.(resumedAttachmentStore)
	if !ok {
		return nil
	}
	_, guard := originalAttachmentsWithFollowUps(ctx, queue, store, conversation.ShellJobScope{Key: key, Generation: generation}, origin, recovery.authorized, evaluated, saved)
	return guard
}

// A persisted follow-up handled by this turn can authorize its own delivery.
// Keep the original IDs in the batch claim so a previous uncertain send is
// never replayed just because the same task received another message.
func originalAttachmentsWithFollowUps(ctx context.Context, queue *topicInbox, store resumedAttachmentStore, scope conversation.ShellJobScope, origin int64, authorize func(context.Context) bool, evaluated int64, saved []int64) ([]conversation.AuthoredInput, *attachmentSendGuard) {
	return originalAttachmentsReviewed(ctx, queue, store, scope, origin, authorize, evaluated, saved, false)
}

func originalAttachmentsReviewed(ctx context.Context, queue *topicInbox, store resumedAttachmentStore, scope conversation.ShellJobScope, origin int64, authorize func(context.Context) bool, evaluated int64, saved []int64, reviewLater bool) ([]conversation.AuthoredInput, *attachmentSendGuard) {
	var review *conversation.DeliveryReview
	if reviewLater {
		if !authorize(ctx) || queue.hasPendingUserInput() {
			return nil, nil
		}
		later, err := store.LaterDeliveryInputs(ctx, scope, origin, evaluated)
		if err != nil {
			return nil, nil
		}
		review = conversation.NewDeliveryReview(later)
	}
	verify := func(request context.Context) bool {
		if request.Err() != nil || !authorize(request) || queue.hasPendingUserInput() {
			return false
		}
		current, err := store.ShellGeneration(request, scope.Key)
		if err != nil || current != scope.Generation {
			return false
		}
		if reviewLater {
			later, err := store.LaterDeliveryInputs(request, scope, origin, evaluated)
			return err == nil && review.Matches(later)
		}
		newer, err := store.HasOtherNewerAuthoredInput(request, scope.Key, origin, evaluated)
		return err == nil && !newer
	}
	if !verify(ctx) {
		return nil, nil
	}
	inputs, err := store.AuthoredInputsForTurn(ctx, scope, origin)
	if err != nil || len(inputs) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(inputs))
	for _, input := range inputs {
		id, err := strconv.ParseInt(input.MessageID, 10, 64)
		if err != nil || id <= 0 {
			return nil, nil
		}
		ids = append(ids, id)
	}
	ids = append(ids, saved...)
	return inputs, &attachmentSendGuard{review: review, verify: verify, claim: func(ctx context.Context) error {
		if !verify(ctx) {
			return sqlite.ErrNotFound
		}
		return store.ClaimTelegramArtifactAttempt(ctx, scope, ids)
	}}
}

func (item incoming) attachmentSourceIDs() []int64 {
	if item.album != nil {
		var ids []int64
		for _, member := range item.album.members {
			ids = append(ids, member.attachmentSourceIDs()...)
		}
		return ids
	}
	if item.messageID > 0 && (item.directText || item.artifactText) && item.isUserInput() && item.callback == nil && item.menuClick == nil {
		return []int64{int64(item.messageID)}
	}
	return nil
}
