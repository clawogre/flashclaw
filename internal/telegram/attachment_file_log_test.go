package telegram

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	require.Len(t, rows, 9)
	assert.Equal(t, "ready", rows[1]["outcome"])
	assert.Equal(t, "acknowledged", rows[3]["outcome"])
	assert.EqualValues(t, 101, rows[3]["message_id"])
	assert.Equal(t, true, rows[3]["media_confirmed"])
	assert.Equal(t, "unconfirmed", rows[5]["outcome"])
	assert.Equal(t, "acknowledged", rows[5]["message_outcome"])
	assert.Equal(t, false, rows[5]["media_confirmed"])
	assert.Equal(t, "media_receipt_missing", rows[5]["reason"])
	assert.EqualValues(t, 102, rows[5]["message_id"])
	assert.Equal(t, "invalid_response", rows[7]["outcome"])
	assert.EqualValues(t, 43, rows[7]["receipt_thread_id"])
	assert.Equal(t, "unconfirmed", rows[8]["outcome"])
	assert.EqualValues(t, 1, rows[8]["confirmed_files"])
	assert.EqualValues(t, 2, rows[8]["unconfirmed_files"])
	assert.EqualValues(t, 0, rows[8]["not_attempted_files"])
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
