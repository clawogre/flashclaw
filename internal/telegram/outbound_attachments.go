package telegram

import (
	"context"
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

	"flashclaw/internal/artifact"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

const (
	attachmentValidationNotice    = "⚠️ 未发送附件。请检查附件指令中的原始文件路径、文件类型和大小。"
	attachmentContextNotice       = "⚠️ 未发送附件。请在当前 Telegram 话题中直接提出发送请求。"
	attachmentNotStartedNotice    = "⚠️ 附件未发送（未发起上传）。"
	photoAttachmentRejectedNotice = "⚠️ 照片未发送（Telegram 拒绝整条图文消息）。"
	attachmentUnconfirmedNotice   = "⚠️ Telegram 未确认附件发送结果。部分或全部附件可能已送达，请先检查当前聊天或话题。"
)

// The rich message was acknowledged, but its photo blocks were not confirmed.
type richPhotoReceiptError struct{ cause error }

func (e *richPhotoReceiptError) Error() string { return "Telegram rich photo receipt unconfirmed" }
func (e *richPhotoReceiptError) Unwrap() error { return e.cause }

// Hosted Bot API sendPhoto limit: https://core.telegram.org/bots/api#sendphoto
const maxTelegramPhotoBytes = 10_000_000

type preparedAttachment struct {
	artifact.Directive
	info      os.FileInfo
	snapshot  string
	extension string
}

// This runs only after the final reply has been saved and progress has stopped.
func (m *mediaTransport) sendFinalAttachments(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, attachments []artifact.Directive, logger *zap.Logger) (string, error) {
	fields := []zap.Field{zap.Int64("chat_id", k.ChatID), zap.Int("thread_id", k.ThreadID), zap.Int("file_count", len(attachments))}
	var batch string
	logBatch := func(stage, outcome string, details ...zap.Field) {
		if batch != "" {
			details = append(details, zap.String("batch_id", batch))
		}
		servicelog.Debug(ctx, "Telegram attachment batch", append(append(fields[:len(fields):len(fields)], zap.String("stage", stage), zap.String("outcome", outcome)), details...)...)
	}
	logBatch("prepare", "started")
	if err := acquireMediaSlot(ctx, m.slots); err != nil {
		logBatch("prepare", "slot_unavailable")
		return attachmentNotStartedNotice, fmt.Errorf("start final attachment delivery: %w", err)
	}
	dir, err := os.MkdirTemp("", "flashclaw-telegram-outbound-")
	var files []preparedAttachment
	if err == nil {
		defer os.RemoveAll(dir)
		files, err = m.readOutboundAttachments(ctx, dir, attachments)
	}
	<-m.slots
	if err != nil {
		logBatch("prepare", "validation_failed")
		_, replyErr := sendFinalReply(ctx, b, k, reply, logger)
		return attachmentValidationNotice, errors.Join(err, replyErr)
	}

	logBatch("prepare", "ready")
	guard, _ := ctx.Value(attachmentSendGuardKey{}).(*attachmentSendGuard)
	checked := func() bool { return guard == nil || guard.verify == nil || guard.verify(ctx) }

	if !checked() {
		logBatch("delivery", "not_started", zap.String("reason", "source_changed"))
		_, replyErr := sendFinalReply(ctx, b, k, reply, logger)
		return attachmentResumePaused, replyErr
	}
	var msg *models.Message
	// For a small photo set preserve the existing inline presentation. Larger
	// sets use individual requests, so no batch count or size rejects delivery.
	if len(files) <= 3 && !slices.ContainsFunc(files, func(file preparedAttachment) bool { return file.Kind != "photo" }) {
		uploadCtx := context.WithValue(ctx, richPhotoUploadKey{}, true)
		batch = generatedid.New(generatedid.AttachmentBatch)
		logBatch("rich_photo_upload", "submitted")
		var attempts int
		msg, attempts, err = sendLoggedFinalReply(uploadCtx, k, func(attempt int) {
			logBatch("rich_photo_upload", "attempted", zap.Int("attempt", attempt))
		}, func(request context.Context) (*models.Message, error) {
			return sendRichPhotoReply(request, b, k, reply, files, batch)
		})
		if errors.Is(err, errTelegramAttachmentClaim) {
			logBatch("rich_photo_upload", "not_attempted", zap.String("reason", "source_unavailable_or_already_registered"), zap.Error(err))
			_, replyErr := sendFinalReply(ctx, b, k, reply, logger)
			return attachmentResumePaused, replyErr
		}
		if errors.Is(err, errTelegramAttachmentScopeChanged) {
			logBatch("rich_photo_upload", "not_attempted", zap.String("reason", "source_changed"))
			return attachmentResumePaused, nil
		}
		reason, photos, receiptErr := confirmRichPhotos(k, msg, len(files), err)
		fields := []zap.Field{zap.Int("expected_photo_blocks", len(files)), zap.Int("attempt_count", attempts)}
		if msg != nil {
			fields = append(fields, zap.Int("message_id", msg.ID), zap.Int64("receipt_chat_id", msg.Chat.ID),
				zap.Int("receipt_thread_id", msg.MessageThreadID), zap.Int("confirmed_photo_blocks", photos))
		}
		if receiptErr != nil {
			outcome, notice := "unconfirmed", attachmentUnconfirmedNotice
			if failure, ok := errors.AsType[*turnprogress.ReplyDeliveryError](receiptErr); ok {
				switch failure.Outcome {
				case "rejected":
					outcome, notice = "rejected", photoAttachmentRejectedNotice
				case "not_attempted":
					outcome, notice = "not_attempted", attachmentNotStartedNotice
					reason = telegramRequestOutcome(receiptErr, false, "")
				}
			}
			logBatch("rich_photo_upload", outcome, append(fields, zap.String("reason", reason))...)
			if err == nil {
				return attachmentUnconfirmedNotice, &richPhotoReceiptError{cause: receiptErr}
			}
			return notice, fmt.Errorf("send rich photo reply: %w", receiptErr)
		}
		logBatch("rich_photo_upload", "acknowledged", fields...)
		return "", nil
	} else {
		_, err = sendFinalReply(ctx, b, k, reply, logger)
	}
	if err != nil {
		logBatch("delivery", "not_started", zap.String("reason", "preceding_text_unconfirmed"))
		return attachmentNotStartedNotice, fmt.Errorf("send text before attachments: %w", err)
	}
	var attemptedFiles, confirmedFiles int
	logDelivery := func(outcome string) {
		logBatch("delivery", outcome, zap.Int("confirmed_files", confirmedFiles),
			zap.Int("unconfirmed_files", attemptedFiles-confirmedFiles), zap.Int("not_attempted_files", len(files)-attemptedFiles))
	}
	pause := func() string {
		if attemptedFiles != 0 {
			return attachmentResumePartial
		}
		return attachmentResumePaused
	}
	for _, file := range files {
		if !checked() {
			logDelivery("source_changed")
			return pause(), nil
		}
		confirmed, attempted, err := sendSeparateAttachment(ctx, b, k, file)
		if !attempted && errors.Is(err, errTelegramAttachmentClaim) {
			logBatch("delivery", "not_started", zap.String("reason", "source_unavailable_or_already_registered"), zap.Error(err))
			return attachmentResumePaused, nil
		}
		if !attempted && errors.Is(err, errTelegramAttachmentScopeChanged) {
			logDelivery("source_changed")
			return pause(), nil
		}
		if attempted {
			attemptedFiles++
		}
		if err != nil {
			logDelivery("unconfirmed")
			return attachmentUnconfirmedNotice, fmt.Errorf("send separate attachment: %w", err)
		}
		if confirmed {
			confirmedFiles++
		}
	}
	outcome := "acknowledged"
	if confirmedFiles != len(files) {
		outcome = "unconfirmed"
	}
	logDelivery(outcome)
	return "", nil
}

func (m *mediaTransport) readOutboundAttachments(ctx context.Context, dir string, attachments []artifact.Directive) ([]preparedAttachment, error) {
	files := make([]preparedAttachment, 0, len(attachments))
	for i, attachment := range attachments {
		base := m.workspace
		// Preserve the old logical name for deployments with a separate data directory.
		if tools.IsManagedOutboundPath(attachment.Path) {
			base = m.mediaRoot()
		}
		file, err := readOutboundAttachment(ctx, base, filepath.Join(dir, fmt.Sprint(i)), attachment)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(files, func(prior preparedAttachment) bool { return os.SameFile(prior.info, file.info) }) {
			return nil, errors.New("duplicate outbound file")
		}
		files = append(files, file)
	}
	return files, nil
}

func readOutboundAttachment(ctx context.Context, base, snapshot string, attachment artifact.Directive) (preparedAttachment, error) {
	limit := int64(tools.MaxTelegramUploadBytes)
	if attachment.Kind == "photo" {
		limit = maxTelegramPhotoBytes
	}
	f, info, err := tools.OpenOutboundOriginal(base, attachment.Path, limit)
	if err != nil {
		return preparedAttachment{}, fmt.Errorf("open outbound attachment: %w", err)
	}
	defer f.Close()
	copyFile, err := os.OpenFile(snapshot, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return preparedAttachment{}, fmt.Errorf("stage outbound attachment: %w", err)
	}
	defer copyFile.Close()
	// Keep byte-identical originals for validation, upload and retry without
	// retaining the entire batch in memory or reopening original paths.
	n, err := io.Copy(copyFile, io.LimitReader(contextReader{ctx, f}, limit+1))
	after, statErr := f.Stat()
	if err != nil || statErr != nil || n != info.Size() || after.Size() != n || !after.ModTime().Equal(info.ModTime()) {
		return preparedAttachment{}, errors.New("could not read a complete outbound attachment")
	}
	file := preparedAttachment{Directive: attachment, info: info, snapshot: snapshot}
	if attachment.Kind == "photo" {
		if _, err := copyFile.Seek(0, io.SeekStart); err != nil {
			return preparedAttachment{}, err
		}
		switch strings.ToLower(filepath.Ext(info.Name())) {
		case ".jpeg", ".jpg":
			_, err = jpeg.DecodeConfig(contextReader{ctx, copyFile})
			file.extension = ".jpg"
		case ".png":
			_, err = png.DecodeConfig(contextReader{ctx, copyFile})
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

func sendRichPhotoReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, files []preparedAttachment, batch string) (*models.Message, error) {
	msg, err := queueTelegramMessage(ctx, k.ChatID, outboxSendRich, sendTimeout, progressVersion{}, func(request context.Context) (*models.Message, error) {
		var snapshots []*os.File
		for _, file := range files {
			snapshot, err := os.Open(file.snapshot)
			if err != nil {
				return nil, fmt.Errorf("open prepared photo: %w", err)
			}
			defer snapshot.Close()
			snapshots = append(snapshots, snapshot)
		}
		return b.SendRichMessage(request, &bot.SendRichMessageParams{ChatID: k.ChatID, MessageThreadID: k.ThreadID,
			RichMessage: richPhotoReply(reply, files, snapshots, batch)})
	})
	noteBotMessage(ctx, msg, err)
	return msg, confirmSend(k, msg, err)
}

func richPhotoReply(reply string, files []preparedAttachment, snapshots []*os.File, batch string) models.InputRichMessage {
	var markdown strings.Builder
	markdown.WriteString(reply)
	rich := models.InputRichMessage{Media: make([]models.InputRichMessageMedia, 0, len(files))}
	for i, file := range files {
		// Keep Telegram's media identifiers and multipart names independent
		// of model-controlled Markdown and local filenames.
		id := fmt.Sprintf("attachment-%s-%d", batch, i+1)
		fmt.Fprintf(&markdown, "\n\n![Photo](tg://photo?id=%s)", id)
		rich.Media = append(rich.Media, models.InputRichMessageMedia{
			ID: id,
			Media: &models.InputMediaPhoto{
				Media:           "attach://" + id + file.extension,
				MediaAttachment: io.NewSectionReader(snapshots[i], 0, file.info.Size()),
				Caption:         file.Caption,
			},
		})
	}
	rich.Markdown = markdown.String()
	return rich
}

func sendSeparateAttachment(ctx context.Context, b *bot.Bot, k conversation.Key, file preparedAttachment) (mediaConfirmed, attempted bool, err error) {
	kind := outboxSendDocument
	if file.Kind == "photo" {
		kind = outboxSendPhoto
	}
	fields := []zap.Field{zap.Int64("chat_id", k.ChatID), zap.Int("thread_id", k.ThreadID), zap.String("kind", file.Kind), zap.Int64("bytes", file.info.Size())}
	servicelog.Debug(ctx, "Telegram attachment upload", append(fields, zap.String("outcome", "submitted"))...)
	request, observation := observeTelegramRequest(ctx, func(attempt int) {
		servicelog.Debug(ctx, "Telegram attachment upload", append(fields, zap.String("outcome", "attempted"), zap.Int("attempt", attempt))...)
	})
	msg, err := queueTelegramMessage(request, k.ChatID, kind, sendTimeout, progressVersion{}, func(request context.Context) (*models.Message, error) {
		snapshot, err := os.Open(file.snapshot)
		if err != nil {
			return nil, err
		}
		defer snapshot.Close()
		input := &models.InputFileUpload{Filename: file.info.Name(), Data: snapshot}
		if file.Kind == "photo" {
			return b.SendPhoto(request, &bot.SendPhotoParams{ChatID: k.ChatID, MessageThreadID: k.ThreadID, Photo: input, Caption: file.Caption})
		}
		return b.SendDocument(request, &bot.SendDocumentParams{ChatID: k.ChatID, MessageThreadID: k.ThreadID, Document: input, Caption: file.Caption})
	})
	noteBotMessage(ctx, msg, err)
	err = confirmSend(k, msg, err)
	if msg != nil {
		fields = append(fields, zap.Int("message_id", msg.ID), zap.Int64("receipt_chat_id", msg.Chat.ID), zap.Int("receipt_thread_id", msg.MessageThreadID))
	}
	messageOutcome := telegramRequestOutcome(err, err == nil, "acknowledged")
	outcome := messageOutcome
	var reason string
	attempts := observation.count()
	if attempts == 0 {
		outcome, reason = "not_attempted", messageOutcome
	} else if err == nil {
		if file.Kind == "photo" {
			mediaConfirmed = slices.ContainsFunc(msg.Photo, func(p models.PhotoSize) bool { return p.FileID != "" })
		} else {
			mediaConfirmed = msg.Document != nil && msg.Document.FileID != ""
		}
		if !mediaConfirmed {
			outcome, reason = "unconfirmed", "media_receipt_missing"
		}
	}
	servicelog.Debug(ctx, "Telegram attachment upload", append(fields, zap.String("outcome", outcome),
		zap.Int("attempt_count", attempts), zap.String("message_outcome", messageOutcome), zap.Bool("media_confirmed", mediaConfirmed), zap.String("reason", reason))...)
	// A missing media receipt affects diagnostics only. Do not retry or stop
	// later uploads if the original message receipt passed validation.
	return mediaConfirmed, attempts != 0, err
}

// attachmentReceiptMismatch classifies a receipt already rejected by confirmSend.
func attachmentReceiptMismatch(k conversation.Key, msg *models.Message) string {
	switch {
	case msg == nil:
		return "receipt_missing"
	case msg.ID <= 0:
		return "invalid_message_id"
	case msg.Chat.ID != 0 && msg.Chat.ID != k.ChatID:
		return "receipt_chat_mismatch"
	default:
		return "receipt_thread_mismatch"
	}
}

func confirmRichPhotos(k conversation.Key, msg *models.Message, count int, err error) (string, int, error) {
	// sendRichReply already runs confirmSend and retains the returned message
	// when that validation fails. Classify that receipt before treating it
	// like a transport failure.
	if err != nil && !errors.Is(err, errTelegramUnconfirmed) {
		return "request_failed", 0, err
	}
	if !acknowledgesTopic(msg, k) {
		if err == nil {
			err = errTelegramUnconfirmed
		}
		return attachmentReceiptMismatch(k, msg), 0, err
	}
	if err != nil {
		return "receipt_unconfirmed", 0, err
	}
	// The generated photo references are the last blocks of the rich reply.
	unconfirmed := errors.New("rich photo blocks not acknowledged by Telegram")
	if msg.RichMessage == nil {
		return "photo_blocks_missing", 0, unconfirmed
	}
	blocks := msg.RichMessage.Blocks
	var photos int
	for _, block := range blocks[max(0, len(blocks)-count):] {
		photo := block.RichBlockPhoto
		if photo != nil && slices.ContainsFunc(photo.Photo, func(p models.PhotoSize) bool { return p.FileID != "" }) {
			photos++
		}
	}
	if photos != count {
		return "photo_blocks_insufficient", photos, unconfirmed
	}
	return "", photos, nil
}
