package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

func TestAttachmentFileLogSeparatesPartialDelivery(t *testing.T) {
	const body = "synthetic bytes excluded from file logs"
	media := attachmentTestWorkspace(t, map[string]string{"fixture-one.txt": body, "fixture-two.txt": body, "fixture-three.txt": body})
	key := conversation.Key{ChatID: -100, ThreadID: 42}
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx := servicelog.WithTurn(servicelog.WithLogger(t.Context(), daily.Logger()), "fixture-attachment-turn")
	sends := 0
	b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
		checkAttachmentTopic(t, method, r, key)
		w := httptest.NewRecorder()
		receipt := models.Message{ID: 50, MessageThreadID: key.ThreadID}
		if method == "sendDocument" {
			sends++
			receipt.ID = 100 + sends
			receipt.Chat.ID = key.ChatID
			if sends != 2 {
				receipt.Document = &models.Document{FileID: "fixture-file-id"}
			}
			if sends == 3 {
				receipt.IsTopicMessage, receipt.MessageThreadID = true, key.ThreadID+1
			}
		}
		telegramOK(w, receipt)
		return w.Result(), nil
	})
	_, err = media.sendFinalAttachments(ctx, b, key, "fixture reply", []outboundAttachment{
		{"document", "media/outbound/fixture-one.txt", ""}, {"document", "media/outbound/fixture-two.txt", ""},
		{"document", "media/outbound/fixture-three.txt", ""},
	}, zap.NewNop())
	require.ErrorIs(t, err, errTelegramUnconfirmed)
	assert.Equal(t, 3, sends)
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var rows []map[string]any
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), body)
		assert.NotContains(t, string(data), "fixture-one.txt")
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			msg, _ := row["msg"].(string)
			if strings.HasPrefix(msg, "Telegram attachment ") {
				assert.Equal(t, "fixture-attachment-turn", row["turn_id"])
				rows = append(rows, row)
			}
		}
	}
	require.Len(t, rows, 12)
	assert.Equal(t, "ready", rows[1]["outcome"])
	assert.Equal(t, "acknowledged", rows[4]["outcome"])
	assert.EqualValues(t, 101, rows[4]["message_id"])
	assert.Equal(t, true, rows[4]["media_confirmed"])
	assert.Equal(t, "unconfirmed", rows[7]["outcome"])
	assert.Equal(t, "acknowledged", rows[7]["message_outcome"])
	assert.Equal(t, false, rows[7]["media_confirmed"])
	assert.Equal(t, "media_receipt_missing", rows[7]["reason"])
	assert.EqualValues(t, 102, rows[7]["message_id"])
	assert.Equal(t, "invalid_response", rows[10]["outcome"])
	assert.EqualValues(t, 43, rows[10]["receipt_thread_id"])
	assert.Equal(t, "unconfirmed", rows[11]["outcome"])
	assert.EqualValues(t, 1, rows[11]["confirmed_files"])
	assert.EqualValues(t, 2, rows[11]["unconfirmed_files"])
	assert.EqualValues(t, 0, rows[11]["not_attempted_files"])
}

func TestRichPhotoFileLogExplainsReceiptMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		thread       int
	}{
		{"wrong topic", "receipt_thread_mismatch", 43},
		{"text-only result", "photo_blocks_missing", 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, png := testAttachmentPhotos(t)
			media := attachmentTestWorkspace(t, map[string]string{"fixture.png": png})
			key := conversation.Key{ChatID: -100, ThreadID: 42}
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, daily.Close()) })
			ctx := servicelog.WithLogger(t.Context(), daily.Logger())
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				assert.Equal(t, "sendRichMessage", method)
				checkAttachmentTopic(t, method, r, key)
				w := httptest.NewRecorder()
				telegramOK(w, models.Message{ID: 81, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: true, MessageThreadID: tc.thread, Text: "text-only receipt"})
				return w.Result(), nil
			})
			_, err = media.sendFinalAttachments(ctx, b, key, "fixture reply", []outboundAttachment{{"photo", "media/outbound/fixture.png", ""}}, zap.NewNop())
			require.Error(t, err)
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			var receipts []map[string]any
			for _, path := range paths {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.NotContains(t, string(data), "text-only receipt")
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					if line == "" {
						continue
					}
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row["stage"] == "rich_photo_upload" && row["outcome"] == "unconfirmed" {
						receipts = append(receipts, row)
					}
				}
			}
			require.Len(t, receipts, 1)
			row := receipts[0]
			assert.Equal(t, tc.reason, row["reason"])
			assert.Equal(t, float64(key.ChatID), row["chat_id"])
			assert.Equal(t, float64(key.ChatID), row["receipt_chat_id"])
			assert.Equal(t, float64(key.ThreadID), row["thread_id"])
			assert.Equal(t, float64(tc.thread), row["receipt_thread_id"])
			assert.Equal(t, float64(1), row["expected_photo_blocks"])
			assert.Equal(t, float64(0), row["confirmed_photo_blocks"])
		})
	}
}

func TestAttachmentFileLogCountsOutboxRejectionAsNotAttempted(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	media := attachmentTestWorkspace(t, map[string]string{"fixture.txt": "synthetic"})
	key := conversation.Key{ChatID: -100, ThreadID: 42}
	synctest.Test(t, func(t *testing.T) {
		daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
		require.NoError(t, err)
		defer func() { assert.NoError(t, daily.Close()) }()
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		ctx := servicelog.WithLogger(context.WithValue(t.Context(), outboxKey{}, o), daily.Logger())
		var methods []string
		b := attachmentTestBot(t, func(method string, _ *http.Request) (*http.Response, error) {
			methods = append(methods, method)
			if method == "sendRichMessage" {
				// While the preceding text is in-flight, fill the chat's queue
				// and keep it in cooldown so it cannot pop an item first.
				o.mu.Lock()
				o.chats[key.ChatID].blockedUntil = time.Now().Add(time.Minute)
				o.mu.Unlock()
				for range outboxCapacity {
					op := testOutboxOperation(ctx, func(context.Context) (*models.Message, error) {
						t.Error("queued fixture must not start during the cooldown")
						return nil, nil
					})
					assert.NoError(t, o.enqueue(key.ChatID, op))
				}
			}
			w := httptest.NewRecorder()
			telegramOK(w, models.Message{ID: 99, Chat: models.Chat{ID: key.ChatID}, MessageThreadID: key.ThreadID})
			return w.Result(), nil
		})
		_, err = media.sendFinalAttachments(ctx, b, key, "fixture", []outboundAttachment{{"document", "media/outbound/fixture.txt", ""}}, zap.NewNop())
		require.ErrorIs(t, err, errTelegramOutboxFull)
		assert.Equal(t, []string{"sendRichMessage"}, methods)
	})
	files := telegramFileEvents(t, dir, "Telegram attachment upload")
	require.Len(t, files, 2)
	assert.Equal(t, "submitted", files[0]["outcome"])
	assert.Equal(t, "not_attempted", files[1]["outcome"])
	assert.Equal(t, "queue_full", files[1]["reason"])
	assert.EqualValues(t, 0, files[1]["attempt_count"])
	batches := telegramFileEvents(t, dir, "Telegram attachment batch")
	require.Len(t, batches, 3)
	assert.EqualValues(t, 0, batches[2]["confirmed_files"])
	assert.EqualValues(t, 0, batches[2]["unconfirmed_files"])
	assert.EqualValues(t, 1, batches[2]["not_attempted_files"])
}

func TestDeliverTurnDoesNotAcknowledgeTextOnlyAttachmentReceipt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	key := conversation.Key{ChatID: -100, ThreadID: 42}
	media := attachmentTestWorkspace(t, map[string]string{"fixture.txt": "synthetic"})
	var methods []string
	b := attachmentTestBot(t, func(method string, _ *http.Request) (*http.Response, error) {
		methods = append(methods, method)
		w := httptest.NewRecorder()
		telegramOK(w, models.Message{ID: 90 + len(methods), Chat: models.Chat{ID: key.ChatID}, MessageThreadID: key.ThreadID})
		return w.Result(), nil
	})
	reply := finalReply{text: "fixture", media: media, attachments: []outboundAttachment{{"document", "media/outbound/fixture.txt", ""}}}
	require.True(t, deliverTurn(ctx, b, key, "answer", reply, nil, "fixture", daily.Logger()))
	assert.Equal(t, []string{"sendRichMessage", "sendDocument"}, methods)
	assert.Empty(t, telegramFileEvents(t, dir, "Telegram reply acknowledged"))
	assert.Len(t, telegramFileEvents(t, dir, "Telegram reply workflow completed"), 1)
	batches := telegramFileEvents(t, dir, "Telegram attachment batch")
	require.Len(t, batches, 3)
	assert.Equal(t, "unconfirmed", batches[2]["outcome"])
	assert.EqualValues(t, 1, batches[2]["unconfirmed_files"])
}

func TestRichPhotoFallbackTextFileLogRetainsReceiptAndGatesUpload(t *testing.T) {
	for _, thread := range []int{42, 43} {
		name := "matching topic"
		if thread == 43 {
			name = "wrong topic"
		}
		t.Run(name, func(t *testing.T) {
			_, png := testAttachmentPhotos(t)
			media := attachmentTestWorkspace(t, map[string]string{"fixture.png": png})
			key := conversation.Key{ChatID: -100, ThreadID: 42}
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			ctx := servicelog.WithLogger(t.Context(), daily.Logger())
			var methods []string
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				methods = append(methods, method)
				checkAttachmentTopic(t, method, r, key)
				w := httptest.NewRecorder()
				switch method {
				case "sendRichMessage":
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"ok":false,"error_code":404,"description":"Not Found: unknown method"}`)
				case "sendMessage":
					telegramOK(w, models.Message{ID: 81, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: true, MessageThreadID: thread})
				case "sendPhoto":
					telegramOK(w, models.Message{ID: 82, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: true,
						MessageThreadID: key.ThreadID, Photo: []models.PhotoSize{{FileID: "synthetic-photo"}}})
				default:
					t.Errorf("unexpected method %s", method)
				}
				return w.Result(), nil
			})
			notice, err := media.sendFinalAttachments(ctx, b, key, "fixture reply", []outboundAttachment{{"photo", "media/outbound/fixture.png", ""}}, zap.NewNop())
			rows := telegramFileEvents(t, dir, "Telegram attachment batch")
			var batchID any
			var fallback []map[string]any
			for _, row := range rows {
				if row["stage"] == "rich_photo_upload" && row["outcome"] == "fallback" {
					batchID = row["batch_id"]
				}
				if row["stage"] == "rich_photo_fallback_text" {
					fallback = append(fallback, row)
				}
			}
			require.NotEmpty(t, batchID)
			require.Len(t, fallback, 3)
			assert.Equal(t, "submitted", fallback[0]["outcome"])
			assert.Equal(t, "attempted", fallback[1]["outcome"])
			assert.EqualValues(t, 1, fallback[1]["attempt"])
			for _, row := range fallback {
				assert.Equal(t, batchID, row["batch_id"])
			}
			receipt := fallback[2]
			assert.EqualValues(t, 1, receipt["attempt_count"])
			assert.EqualValues(t, 81, receipt["message_id"])
			assert.EqualValues(t, key.ChatID, receipt["receipt_chat_id"])
			assert.EqualValues(t, key.ThreadID, receipt["thread_id"])
			assert.EqualValues(t, thread, receipt["receipt_thread_id"])
			assert.Equal(t, batchID, rows[len(rows)-1]["batch_id"])
			if thread == key.ThreadID {
				require.NoError(t, err)
				assert.Empty(t, notice)
				assert.Equal(t, []string{"sendRichMessage", "sendMessage", "sendPhoto"}, methods)
				assert.Equal(t, "acknowledged", receipt["outcome"])
			} else {
				require.ErrorIs(t, err, errTelegramUnconfirmed)
				assert.Equal(t, attachmentNotStartedNotice, notice)
				assert.Equal(t, []string{"sendRichMessage", "sendMessage"}, methods)
				assert.Equal(t, "invalid_response", receipt["outcome"])
				assert.Equal(t, "receipt_thread_mismatch", receipt["reason"])
				assert.Equal(t, "not_started", rows[len(rows)-1]["outcome"])
			}
		})
	}
}
