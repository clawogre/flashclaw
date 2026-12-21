package sqlite

import (
	"context"
	"database/sql"
	"errors"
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
	return s.BeginFeishuMediaTurn(ctx, key, input, target, []MediaPart{{MessageKey: message, Kind: "document", FileRef: &ref}})
}

// BeginFeishuQuotedFileTurn registers a new request against a file already
// held by the verified parent message in this same conversation.
func (s *ChannelSession) BeginFeishuQuotedFileTurn(ctx context.Context, key conversation.Key, input conversation.UserInput, target, message, ref string) (int64, error) {
	if input.NativeReplyID == "" || input.NativeReplyID == message {
		return 0, ErrNotFound
	}
	return s.beginFeishuMediaTurn(ctx, key, input, target, []MediaPart{{MessageKey: message, Kind: "document", FileRef: &ref}}, input.NativeReplyID)
}

// BeginFeishuMediaTurn persists a native post, all of its authorized media,
// and its first user input together. The receipt covers the complete bundle.
func (s *ChannelSession) BeginFeishuMediaTurn(ctx context.Context, key conversation.Key, input conversation.UserInput, target string, parts []MediaPart) (int64, error) {
	if len(parts) > 10 {
		return 0, ErrNotFound
	}
	return s.beginFeishuMediaTurn(ctx, key, input, target, parts, "")
}

// BeginFeishuExtendedMediaTurn records verified extended inbound data without
// applying the legacy rich-post attachment count.
func (s *ChannelSession) BeginFeishuExtendedMediaTurn(ctx context.Context, key conversation.Key, input conversation.UserInput, target string, parts []MediaPart) (int64, error) {
	return s.beginFeishuMediaTurn(ctx, key, input, target, parts, "")
}

func (s *ChannelSession) beginFeishuMediaTurn(ctx context.Context, key conversation.Key, input conversation.UserInput, target string, parts []MediaPart, reuseParent string) (int64, error) {
	return s.saveFeishuMedia(ctx, key, parts, reuseParent, func(q *db.Queries, ids []string) (int64, error) {
		h := s.History
		id, err := startTurn(ctx, q, h.scope.id, h.excluded, time.Now())
		if err != nil {
			return 0, err
		}
		metadata := inputMetadata{ReplyTarget: target, NativeReplyID: input.NativeReplyID, Authored: input.Authored.Provenance()}
		if metadata.Authored == nil {
			metadata.Authored = conversation.InitialAuthoredInput(ctx)
		}
		if metadata.Authored != nil && metadata.Authored.MessageID != parts[0].MessageKey {
			return 0, fmt.Errorf("media and authored input came from different messages")
		}
		if err := appendInput(ctx, q, h.scope.id, id, "user", sessionInput(input.Text, metadata, ids)); err != nil {
			return 0, err
		}
		return id, nil
	})
}

// SaveFeishuMediaPart registers a single asynchronous part at its original
// position, independently of other downloads and model dispatch. An existing
// native part is never overwritten.
func (s *ChannelSession) SaveFeishuMediaPart(ctx context.Context, part MediaPart) error {
	if part.Part < 0 || part.Part >= 10 {
		return ErrNotFound
	}
	_, err := s.saveFeishuMedia(ctx, s.Key, []MediaPart{part}, "", nil)
	return err
}

func (s *ChannelSession) saveFeishuMedia(ctx context.Context, key conversation.Key, parts []MediaPart, reuseParent string, begin func(*db.Queries, []string) (int64, error)) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	h := s.History
	if key != s.Key || len(parts) == 0 || parts[0].MessageKey == "" {
		return 0, ErrNotFound
	}
	root, err := s.FeishuDataRoot(ctx)
	if err != nil {
		return 0, err
	}
	message := parts[0].MessageKey
	var ids []string
	for i, part := range parts {
		if part.MessageKey != message || (begin != nil && part.Part != i) {
			return 0, fmt.Errorf("invalid Feishu media part")
		}
		switch {
		case part.Kind == "image" && part.ImageID != nil && part.FileRef == nil:
			ids = append(ids, *part.ImageID)
		case part.Kind == "document" && part.FileRef != nil && part.ImageID == nil && validSharedInboundRef(*part.FileRef):
			if err := syncMediaFile(root, *part.FileRef, true); err != nil {
				return 0, err
			}
		default:
			return 0, fmt.Errorf("invalid Feishu inbound media reference")
		}
	}
	var id int64
	err = h.store.write(ctx, func(q *db.Queries) error {
		bundle := "message:" + message
		if begin != nil {
			exists, err := q.HasMediaBundle(ctx, db.HasMediaBundleParams{ConversationID: h.scope.id, BundleKey: bundle})
			if err != nil {
				return err
			}
			if exists != 0 {
				return ErrConflict
			}
			id, err = begin(q, ids)
			if err != nil {
				return err
			}
		}
		for _, part := range parts {
			if part.FileRef != nil {
				if reuseParent == "" {
					if err := checkSharedInboundRef(ctx, q, *part.FileRef); err != nil {
						return err
					}
				} else {
					ref, err := q.GetAttachmentRef(ctx, db.GetAttachmentRefParams{
						ConversationID: h.scope.id, ExternalMessageKey: reuseParent, PartNo: part.Part,
					})
					if errors.Is(err, sql.ErrNoRows) || (err == nil && ref != *part.FileRef) {
						return ErrNotFound
					}
					if err != nil {
						return err
					}
				}
			}
			if err := q.InsertMediaPart(ctx, db.InsertMediaPartParams{
				ConversationID: h.scope.id, ExternalMessageKey: message, BundleKey: bundle,
				PartNo: part.Part, BundleOrder: int64(part.Part), MediaKind: part.Kind, FileRef: nullString(part.FileRef), ImageID: nullString(part.ImageID),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("commit Feishu media and input: %w", err)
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
