package telegram

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

const (
	attachmentValidationNotice  = "⚠️ 未发送附件。请检查附件指令以及 media/outbound/ 下的文件类型和大小。"
	attachmentContextNotice     = "⚠️ 未发送附件。请在当前 Telegram 话题中直接提出发送请求。"
	attachmentNotStartedNotice  = "⚠️ 附件发送未开始。"
	attachmentUnconfirmedNotice = "⚠️ Telegram 未确认附件发送结果。部分或全部附件可能已送达，请先检查当前聊天或话题。"
)

type preparedAttachment struct {
	outboundAttachment
	info      os.FileInfo
	data      []byte
	extension string
}

// This runs only after the final reply has been saved and progress has stopped.
func (m *mediaTransport) sendFinalAttachments(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, attachments []outboundAttachment, logger *zap.Logger) (string, error) {
	if err := acquireMediaSlot(ctx, m.slots); err != nil {
		return attachmentNotStartedNotice, fmt.Errorf("start final attachment delivery: %w", err)
	}
	defer func() { <-m.slots }()
	files, err := readOutboundAttachments(ctx, m.workspace, attachments)
	if err != nil {
		_, replyErr := sendFinalReply(ctx, b, k, reply, logger)
		return attachmentValidationNotice, errors.Join(err, replyErr)
	}

	var msg *models.Message
	if !slices.ContainsFunc(files, func(file preparedAttachment) bool { return file.kind != "photo" }) {
		uploadCtx := context.WithValue(ctx, richPhotoUploadKey{}, true)
		msg, err = sendRichReply(uploadCtx, b, k, richPhotoReply(reply, files))
		if reason := finalReplyFallbackReason(err); reason != "" && ctx.Err() == nil {
			logger.Warn("Telegram rejected the rich photo reply", zap.String("reason", reason))
			msg, err = sendPlainReply(ctx, b, k, reply)
		} else {
			if err := confirmRichPhotos(k, msg, len(files), err); err != nil {
				return attachmentUnconfirmedNotice, fmt.Errorf("send rich photo reply: %w", err)
			}
			return "", nil
		}
	} else {
		msg, err = sendFinalReply(ctx, b, k, reply, logger)
	}
	if err := confirmSend(k, msg, err); err != nil {
		return attachmentNotStartedNotice, fmt.Errorf("send text before attachments: %w", err)
	}
	for _, file := range files {
		if err := sendSeparateAttachment(ctx, b, k, file); err != nil {
			return attachmentUnconfirmedNotice, fmt.Errorf("send separate attachment: %w", err)
		}
	}
	return "", nil
}

func readOutboundAttachments(ctx context.Context, workspace string, attachments []outboundAttachment) ([]preparedAttachment, error) {
	if len(attachments) > maxAttachmentFiles {
		return nil, errors.New("too many outbound attachments")
	}
	files := make([]preparedAttachment, 0, len(attachments))
	remaining := int64(maxAttachmentBytes)
	for _, attachment := range attachments {
		file, err := readOutboundAttachment(ctx, workspace, attachment, remaining)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(files, func(prior preparedAttachment) bool { return os.SameFile(prior.info, file.info) }) {
			return nil, errors.New("duplicate outbound file")
		}
		files = append(files, file)
		remaining -= int64(len(file.data))
	}
	return files, nil
}

func readOutboundAttachment(ctx context.Context, workspace string, attachment outboundAttachment, remaining int64) (preparedAttachment, error) {
	f, info, err := tools.OpenTelegramOutbound(workspace, attachment.path)
	if err != nil {
		return preparedAttachment{}, fmt.Errorf("open outbound attachment: %w", err)
	}
	defer f.Close()
	if info.Size() > remaining {
		return preparedAttachment{}, errors.New("outbound attachments exceed the total upload limit")
	}
	// Use the checked descriptor and bound the actual bytes in case the
	// file changes while reading. Both delivery paths use these same bytes.
	data, err := io.ReadAll(io.LimitReader(contextReader{ctx, f}, min(remaining, tools.MaxTelegramUploadBytes)+1))
	if err != nil || len(data) == 0 || int64(len(data)) != info.Size() {
		return preparedAttachment{}, errors.New("could not read a complete outbound attachment")
	}
	file := preparedAttachment{outboundAttachment: attachment, info: info, data: data}
	if attachment.kind == "photo" {
		switch strings.ToLower(filepath.Ext(info.Name())) {
		case ".jpeg", ".jpg":
			_, err = jpeg.DecodeConfig(bytes.NewReader(data))
			file.extension = ".jpg"
		case ".png":
			_, err = png.DecodeConfig(bytes.NewReader(data))
			file.extension = ".png"
		default:
			return preparedAttachment{}, errors.New("outbound photo must have a JPEG or PNG extension")
		}
		if err != nil {
			return preparedAttachment{}, errors.New("outbound photo must contain a JPEG or PNG matching its extension")
		}
	}
	return file, nil
}

func richPhotoReply(reply string, files []preparedAttachment) models.InputRichMessage {
	var markdown strings.Builder
	markdown.WriteString(reply)
	rich := models.InputRichMessage{Media: make([]models.InputRichMessageMedia, 0, len(files))}
	batch := rand.Text()
	for i, file := range files {
		// Keep Telegram's media identifiers and multipart names independent
		// of model-controlled Markdown and local filenames.
		id := fmt.Sprintf("attachment-%s-%d", batch, i+1)
		fmt.Fprintf(&markdown, "\n\n![Photo](tg://photo?id=%s)", id)
		rich.Media = append(rich.Media, models.InputRichMessageMedia{
			ID: id,
			Media: &models.InputMediaPhoto{
				Media:           "attach://" + id + file.extension,
				MediaAttachment: bytes.NewReader(file.data),
				Caption:         file.caption,
			},
		})
	}
	rich.Markdown = markdown.String()
	return rich
}

func sendSeparateAttachment(ctx context.Context, b *bot.Bot, k conversation.Key, file preparedAttachment) error {
	if err := paceTelegramMessage(ctx, false); err != nil {
		return err
	}
	input := &models.InputFileUpload{Filename: file.info.Name(), Data: bytes.NewReader(file.data)}
	var msg *models.Message
	var err error
	if file.kind == "photo" {
		msg, err = b.SendPhoto(ctx, &bot.SendPhotoParams{ChatID: k.ChatID, MessageThreadID: k.ThreadID, Photo: input, Caption: file.caption})
	} else {
		msg, err = b.SendDocument(ctx, &bot.SendDocumentParams{ChatID: k.ChatID, MessageThreadID: k.ThreadID, Document: input, Caption: file.caption})
	}
	noteBotMessage(ctx, msg, err)
	noteTelegramThrottle(ctx, err)
	return confirmSend(k, msg, err)
}

func confirmSend(k conversation.Key, msg *models.Message, err error) error {
	if err == nil && !acknowledgesTopic(msg, k) {
		return errors.New("Telegram did not acknowledge the message")
	}
	return err
}

func confirmRichPhotos(k conversation.Key, msg *models.Message, count int, err error) error {
	if err := confirmSend(k, msg, err); err != nil {
		return err
	}
	// A successful text-only result does not confirm the uploaded photos.
	// The generated photo references are the last blocks of the rich reply.
	unconfirmed := errors.New("Telegram did not acknowledge the rich photo blocks")
	if msg.RichMessage == nil || len(msg.RichMessage.Blocks) < count {
		return unconfirmed
	}
	for _, block := range msg.RichMessage.Blocks[len(msg.RichMessage.Blocks)-count:] {
		photo := block.RichBlockPhoto
		if photo == nil || !slices.ContainsFunc(photo.Photo, func(p models.PhotoSize) bool { return p.FileID != "" }) {
			return unconfirmed
		}
	}
	return nil
}
