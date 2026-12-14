package telegram

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestTelegramAttachmentIngressFileLogSeparatesSaveReuseAndFailure(t *testing.T) {
	const contents = "synthetic private attachment payload"
	dataDir := t.TempDir()
	_, channels := storetest.Open(t, dataDir)
	key := conversation.Key{ChatID: -123, ThreadID: 7}
	session := bindTestTopic(t, channels, 42, key)
	logDir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), logDir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx := servicelog.WithTurn(servicelog.WithLogger(t.Context(), daily.Logger()), "ingress-fixture")
	b := attachmentTestBot(t, func(method string, _ *http.Request) (*http.Response, error) {
		if method != "getFile" {
			return nil, fmt.Errorf("unexpected fixture method %s", method)
		}
		w := httptest.NewRecorder()
		telegramOK(w, models.File{FilePath: "files/synthetic", FileSize: int64(len(contents))})
		return w.Result(), nil
	})
	downloads := 0
	media := newMediaTransport(t.TempDir(), &http.Client{Transport: finalReplyTransport(func(*http.Request) (*http.Response, error) {
		downloads++
		w := httptest.NewRecorder()
		if downloads == 1 {
			_, _ = w.WriteString(contents)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return w.Result(), nil
	})})
	media.dataDir = dataDir
	groups := scopedMediaGroups{session: session, userID: 42}
	media.groups = groups
	item := incoming{messageID: 10, mediaSenderID: 42,
		attachment: &attachment{kind: "document", id: "synthetic-file-id", fileName: "private-fixture-name.txt"}}
	_, err = groups.receiveAttachment(ctx, b, media, key, item)
	require.NoError(t, err)
	_, err = groups.receiveAttachment(ctx, b, media, key, item)
	require.NoError(t, err)
	assert.Equal(t, 1, downloads)
	item.messageID = 11
	_, err = groups.receiveAttachment(ctx, b, media, key, item)
	require.ErrorIs(t, err, errReceiveMedia)
	assert.Equal(t, 2, downloads)

	rows := telegramFileEvents(t, logDir, "Telegram attachment ingress")
	require.Len(t, rows, 6)
	for i, row := range rows {
		assert.Equal(t, "ingress-fixture", row["turn_id"])
		assert.EqualValues(t, key.ChatID, row["chat_id"])
		assert.EqualValues(t, key.ThreadID, row["thread_id"])
		assert.EqualValues(t, 10+i/4, row["message_id"])
		assert.Equal(t, "document", row["kind"])
	}
	for _, i := range []int{0, 2, 4} {
		assert.Equal(t, "started", rows[i]["outcome"])
	}
	assert.Equal(t, "saved", rows[1]["outcome"])
	assert.Equal(t, "save_receipt", rows[1]["stage"])
	assert.Equal(t, "reused", rows[3]["outcome"])
	assert.Equal(t, "lookup", rows[3]["stage"])
	assert.Equal(t, "failed", rows[5]["outcome"])
	assert.Equal(t, "download_and_stage", rows[5]["stage"])
	paths, err := filepath.Glob(filepath.Join(logDir, "*.log"))
	require.NoError(t, err)
	for _, path := range paths {
		log, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(log), contents)
		assert.NotContains(t, string(log), "private-fixture-name.txt")
	}
}
