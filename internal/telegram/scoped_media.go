package telegram

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-telegram/bot"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/tools"
)

type scopedMediaGroups struct {
	session *single.ChannelSession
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
		return single.ErrNotFound
	}
	nativeGroup := &group.ID
	if strings.HasPrefix(group.ID, standaloneVideoPrefix) {
		nativeGroup = nil
	}
	var parts []single.MediaPart
	for _, member := range group.Members {
		kind := mediaGroupMemberKind(group, member)
		part := single.MediaPart{MessageKey: strconv.Itoa(member.MessageID), Kind: kind, Caption: &member.Caption}
		if kind == "photo" {
			part.Kind, part.ImageID = "image", &member.Reference
		} else {
			ref, err := filepath.Rel(s.session.Media.Name(), member.Reference)
			if err != nil {
				return err
			}
			ref = filepath.ToSlash(ref)
			part.FileRef = &ref
		}
		parts = append(parts, part)
	}
	err := s.session.SaveMedia(ctx, nativeGroup, parts)
	if errors.Is(err, single.ErrConflict) && nativeGroup == nil && len(parts) == 1 && parts[0].ImageID != nil {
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

func (s scopedMediaGroups) LoadTelegramMediaGroup(ctx context.Context, key conversation.Key, userID int64, group string, message int) (conversation.MediaGroup, error) {
	if key != s.session.Key || userID != s.userID {
		return conversation.MediaGroup{}, single.ErrNotFound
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
		return conversation.MediaGroup{}, single.ErrNotFound
	}
	result := conversation.MediaGroup{ID: nativeGroup, Kind: "photo", UserID: userID}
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
			if message > 0 {
				if err := s.session.CheckAttachment(ctx, part.MessageKey, part.Part); err != nil {
					return conversation.MediaGroup{}, err
				}
			}
			member.Reference = filepath.Join(s.session.Media.Name(), filepath.FromSlash(*part.FileRef))
		}
		result.Members = append(result.Members, member)
	}
	return result, nil
}

func (s scopedMediaGroups) receiveAttachment(ctx context.Context, b *bot.Bot, media *mediaTransport, key conversation.Key, item incoming) (string, error) {
	group, err := s.LoadTelegramMediaGroup(ctx, key, item.mediaSenderID, "", item.messageID)
	if err != nil {
		return "", errReceiveMedia
	}
	var path string
	if group.ID != "" {
		if len(group.Members) != 1 || group.Kind != item.attachment.kind || tools.CheckTelegramInbound(media.inboundRoot(), group.Members[0].Reference) != nil {
			return "", errReceiveMedia
		}
		path = group.Members[0].Reference
	} else {
		path, err = media.stage(ctx, b, item.attachment)
		if err != nil {
			return "", err
		}
		caption, _ := quoteEventInput(item.attachment.caption)
		err = s.SaveTelegramMediaGroup(ctx, key, conversation.MediaGroup{
			ID: standaloneVideoPrefix + strconv.Itoa(item.messageID), Kind: item.attachment.kind, UserID: item.mediaSenderID,
			Members: []conversation.MediaGroupMember{{MessageID: item.messageID, Kind: item.attachment.kind, Reference: path, Caption: caption}},
		})
		if err != nil {
			return "", errReceiveMedia
		}
	}
	text := attachmentText(path, item.attachment)
	if text == "" {
		return "", errReceiveMedia
	}
	return text, nil
}
