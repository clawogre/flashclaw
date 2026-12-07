package sqlite

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

var sharedInboundRef = regexp.MustCompile(`^media/inbound/[0-9]{6}_[0-9]{6}/[^/]+$`)

// FeishuDataRoot returns the borrowed shared staging root for an authorized
// Feishu conversation. Use the channel session to register file ownership.
func (s *ChannelSession) FeishuDataRoot(ctx context.Context) (*os.Root, error) {
	if s.History.identity.Channel != "feishu" || s.dataRoot == nil {
		return nil, ErrNotFound
	}
	if err := s.History.check(ctx, s.Key); err != nil {
		return nil, err
	}
	return s.dataRoot, nil
}

// BeginFeishuFileTurn registers the staged file and first input atomically.
// A durable media row is a replay receipt only because it commits with the input.
func (s *ChannelSession) BeginFeishuFileTurn(ctx context.Context, key conversation.Key, input conversation.UserInput, target, message, ref string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	h := s.History
	if key != s.Key || message == "" {
		return 0, ErrNotFound
	}
	root, err := s.FeishuDataRoot(ctx)
	if err != nil {
		return 0, err
	}
	if !validSharedInboundRef(ref) {
		return 0, fmt.Errorf("invalid Feishu inbound file reference")
	}
	if err := syncMediaFile(root, ref, true); err != nil {
		return 0, err
	}
	var id int64
	err = h.store.write(ctx, func(q *db.Queries) error {
		if err := checkSharedInboundRef(ctx, q, ref); err != nil {
			return err
		}
		var err error
		id, err = startTurn(ctx, q, h.scope.id, h.excluded, time.Now())
		if err != nil {
			return err
		}
		metadata := inputMetadata{ReplyTarget: target, NativeReplyID: input.NativeReplyID}
		if err := appendInput(ctx, q, h.scope.id, id, "user", sessionInput(input.Text, metadata, nil)); err != nil {
			return err
		}
		return q.InsertMediaPart(ctx, db.InsertMediaPartParams{
			ConversationID: h.scope.id, ExternalMessageKey: message, BundleKey: "message:" + message,
			MediaKind: "document", FileRef: nullString(&ref),
		})
	})
	if err != nil {
		return 0, fmt.Errorf("commit Feishu file and input: %w", err)
	}
	return id, nil
}

func (s *ChannelSession) checkFeishuFile(ctx context.Context, message string, part int) error {
	if s.dataRoot == nil {
		return ErrNotFound
	}
	ref, err := s.History.store.attachmentRef(ctx, s.History.scope, message, part)
	if err != nil {
		return err
	}
	if !validSharedInboundRef(ref) {
		return ErrNotFound
	}
	f, err := openInboundFile(s.dataRoot, ref)
	if err != nil {
		return err
	}
	return f.Close()
}
