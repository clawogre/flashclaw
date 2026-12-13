package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
)

func TestQuestionFileLogRequiresMatchingReplyAndEdit(t *testing.T) {
	key := conversation.Key{ChatID: -200, ThreadID: 42}
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
		receipt := models.Message{ID: 501, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: true, MessageThreadID: key.ThreadID}
		if method == "editMessageReplyMarkup" {
			receipt.ID = 502
		}
		telegramOK(w, receipt)
	})...)
	require.NoError(t, err)
	const contents = "synthetic question not included in log"
	q := newPendingQuestion(key, tools.TelegramQuestion{Text: contents})
	require.NoError(t, q.send(ctx, b))
	assert.False(t, q.editKeyboard(ctx, b, q.keyboard(), zap.NewNop()))
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var rows []map[string]any
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), contents)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] == "Telegram question card" {
				assert.Equal(t, q.id, row["question_id"])
				rows = append(rows, row)
			}
		}
	}
	require.Len(t, rows, 6)
	assert.Equal(t, "send", rows[0]["operation"])
	assert.Equal(t, "submitted", rows[0]["outcome"])
	assert.Equal(t, "attempted", rows[1]["outcome"])
	assert.Equal(t, "acknowledged", rows[2]["outcome"])
	assert.Equal(t, "edit_keyboard", rows[3]["operation"])
	assert.Equal(t, "attempted", rows[4]["outcome"])
	assert.Equal(t, "invalid_response", rows[5]["outcome"])
	assert.EqualValues(t, 501, rows[5]["expected_message_id"])
	assert.EqualValues(t, 502, rows[5]["message_id"])
}

func TestQuestionFileLogDistinguishesQueueAndRequestCancellation(t *testing.T) {
	for name, queued := range map[string]bool{"queued": true, "at SDK": false} {
		t.Run(name, func(t *testing.T) {
			key := conversation.Key{ChatID: -200, ThreadID: 42}
			q := newPendingQuestion(key, tools.TelegramQuestion{Text: "fixture"})
			rows := canceledTelegramFileEvents(t, queued, key.ChatID, "Telegram question card", "sendMessage", func(ctx context.Context, b *bot.Bot) error {
				return q.send(ctx, b)
			})
			assertCanceledTelegramFileEvents(t, queued, "canceled", rows)
		})
	}
}
