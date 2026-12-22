package telegram

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/go-telegram/bot"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
)

type scopedMediaGroups struct {
	session *sqlite.ChannelSession
	userID  int64
}

func (m *mediaTransport) scopedGroups() (scopedMediaGroups, bool) {
	if m == nil {
		return scopedMediaGroups{}, false
	}
	groups, ok := m.groups.(scopedMediaGroups)
	return groups, ok
}

func (s scopedMediaGroups) SaveTelegramMediaGroup(ctx context.Context, key conversation.Key, group conversation.MediaGroup) error {
	if key != s.session.Key || group.UserID != s.userID {
		return sqlite.ErrNotFound
	}
	nativeGroup := &group.ID
	if strings.HasPrefix(group.ID, standaloneVideoPrefix) {
		nativeGroup = nil
	}
	var parts []sqlite.MediaPart
	for _, member := range group.Members {
		kind := mediaGroupMemberKind(group, member)
		part := sqlite.MediaPart{MessageKey: strconv.Itoa(member.MessageID), Kind: kind, Caption: &member.Caption}
		if kind == "photo" {
			part.Kind, part.ImageID = "image", &member.Reference
		} else {
			ref, err := s.session.TelegramInboundRef(member.Reference)
			if err != nil {
				return err
			}
			part.FileRef = &ref
		}
		parts = append(parts, part)
	}
	err := s.session.SaveMedia(ctx, nativeGroup, parts)
	if errors.Is(err, sqlite.ErrConflict) && nativeGroup == nil && len(parts) == 1 && parts[0].ImageID != nil {
		_, saved, readErr := s.session.MediaBundle(ctx, parts[0].MessageKey, "")
		if readErr != nil {
			return readErr
		}
		if len(saved) == 1 && saved[0].ImageID != nil && *saved[0].ImageID == *parts[0].ImageID {
			return nil
		}
	}
	return err
}

// Native redelivery checks receipts, not whether an old file is still on disk.
func (s scopedMediaGroups) hasMember(ctx context.Context, key conversation.Key, userID int64, group string, message int) (bool, error) {
	if key != s.session.Key || userID != s.userID {
		return false, sqlite.ErrNotFound
	}
	native := strconv.Itoa(message)
	bundle, parts, err := s.session.MediaBundle(ctx, native, "")
	if err != nil || len(parts) == 0 {
		return false, err
	}
	want := "group:" + group
	if strings.HasPrefix(group, standaloneVideoPrefix) {
		want = "message:" + native
	}
	if bundle != want {
		return false, sqlite.ErrConflict
	}
	return true, nil
}

func (s scopedMediaGroups) LoadTelegramMediaGroup(ctx context.Context, key conversation.Key, userID int64, group string, message int) (conversation.MediaGroup, error) {
	if key != s.session.Key || userID != s.userID {
		return conversation.MediaGroup{}, sqlite.ErrNotFound
	}
	var messageKey string
	if message > 0 {
		messageKey = strconv.Itoa(message)
	} else if suffix, ok := strings.CutPrefix(group, standaloneVideoPrefix); ok {
		messageKey, group = suffix, ""
	}
	lookupGroup := group
	if messageKey != "" {
		lookupGroup = ""
	}
	bundle, parts, err := s.session.MediaBundle(ctx, messageKey, lookupGroup)
	if err != nil || len(parts) == 0 {
		return conversation.MediaGroup{}, err
	}
	nativeGroup, grouped := strings.CutPrefix(bundle, "group:")
	if !grouped {
		nativeGroup = standaloneVideoPrefix + strings.TrimPrefix(bundle, "message:")
	}
	if group != "" && nativeGroup != group {
		return conversation.MediaGroup{}, sqlite.ErrNotFound
	}
	result := conversation.MediaGroup{ID: nativeGroup, Kind: "photo", UserID: userID}
	// Album admission only needs the scoped receipt, even if its files were removed.
	if message == 0 {
		return result, nil
	}
	if parts[0].Kind == "document" || parts[0].Kind == "voice" {
		result.Kind = parts[0].Kind
	}
	for _, part := range parts {
		id, err := strconv.Atoi(part.MessageKey)
		if err != nil {
			return conversation.MediaGroup{}, err
		}
		member := conversation.MediaGroupMember{MessageID: id, Kind: part.Kind}
		if part.Caption != nil {
			member.Caption = *part.Caption
		}
		if part.ImageID != nil {
			member.Kind, member.Reference = "photo", *part.ImageID
		} else if part.FileRef != nil {
			member.Reference, err = s.session.TelegramAttachmentPath(ctx, part.MessageKey, part.Part)
			if err != nil {
				return conversation.MediaGroup{}, err
			}
		}
		result.Members = append(result.Members, member)
	}
	// Concurrent image intake and sequential file downloads can commit in
	// either order. The platform numbers, not disk completion, order replies.
	slices.SortFunc(result.Members, func(a, b conversation.MediaGroupMember) int { return cmp.Compare(a.MessageID, b.MessageID) })
	return result, nil
}

func (s scopedMediaGroups) claimInbound(ctx context.Context) (func(string) error, func()) {
	var releases []func()
	return func(ref string) error {
			release, err := s.session.ClaimInbound(ctx, ref)
			if err != nil {
				return err
			}
			releases = append(releases, release)
			return nil
		}, func() {
			for _, release := range releases {
				release()
			}
		}
}

func (s scopedMediaGroups) receiveAttachment(ctx context.Context, b *bot.Bot, media *mediaTransport, key conversation.Key, item incoming) (_ string, retErr error) {
	path, err := s.receiveAttachmentPath(ctx, b, media, key, item)
	if err != nil {
		return "", err
	}
	return attachmentText(path, item.attachment), nil
}

func (s scopedMediaGroups) receiveAttachmentPath(ctx context.Context, b *bot.Bot, media *mediaTransport, key conversation.Key, item incoming) (_ string, retErr error) {
	fields := []zap.Field{zap.Int64("chat_id", key.ChatID), zap.Int("thread_id", key.ThreadID), zap.Int("message_id", item.messageID), zap.String("kind", item.attachment.kind)}
	stage, outcome := "lookup", "reused"
	servicelog.Debug(ctx, "Telegram attachment ingress", append(fields, zap.String("outcome", "started"))...)
	defer func() {
		if retErr != nil {
			outcome = "failed"
		}
		servicelog.Debug(ctx, "Telegram attachment ingress", append(fields, zap.String("outcome", outcome), zap.String("stage", stage))...)
	}()
	if key != s.session.Key || item.mediaSenderID != s.userID {
		return "", errReceiveMedia
	}
	message := strconv.Itoa(item.messageID)
	groupID := item.albumGroup
	bundle := "group:" + groupID
	if groupID == "" {
		groupID = standaloneVideoPrefix + message
		bundle = "message:" + message
	}
	saved, parts, err := s.session.MediaBundle(ctx, message, "")
	if err != nil {
		return "", errReceiveMedia
	}
	var path string
	if len(parts) != 0 {
		if saved != bundle {
			return "", errReceiveMedia
		}
		for _, part := range parts {
			if part.MessageKey == message && part.Kind == item.attachment.receiptKind() && part.FileRef != nil {
				path, err = s.session.TelegramAttachmentPath(ctx, message, part.Part)
				if err != nil {
					return "", errReceiveMedia
				}
				break
			}
		}
	} else {
		admit, release := s.claimInbound(ctx)
		defer release()
		var staged stagedAttachments
		defer staged.finish()
		stage = "download_and_stage"
		path, err = media.stage(ctx, b, item.attachment, admit, &staged)
		if err != nil {
			return "", err
		}
		if path == "" {
			return "", errReceiveMedia
		}
		caption, _ := quoteEventInput(item.attachment.caption)
		if item.indirect && caption != "" {
			caption = "Forwarded caption (reference data):\n" + caption
		}
		stage = "save_receipt"
		err = s.SaveTelegramMediaGroup(ctx, key, conversation.MediaGroup{
			ID: groupID, Kind: item.attachment.receiptKind(), UserID: item.mediaSenderID,
			Members: []conversation.MediaGroupMember{{MessageID: item.messageID, Kind: item.attachment.receiptKind(), Reference: path, Caption: caption}},
		})
		if err != nil {
			return "", errReceiveMedia
		}
		staged.committed = true
		outcome = "saved"
	}
	if path == "" {
		return "", errReceiveMedia
	}
	return path, nil
}
