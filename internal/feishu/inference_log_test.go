package feishu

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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/model"
	"flashclaw/internal/servicelog"
)

func TestFeishuInferenceLogsWithoutTracing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	gemini, err := model.NewGemini("synthetic-key-for-fixture", &http.Client{Transport: imageTestTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"fixture answer\"}]}}]}\n\n"+
			"data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n"+
			"data: {\"usageMetadata\":{\"totalTokenCount\":4}}\n\n")
		return w.Result(), nil
	})})
	require.NoError(t, err)
	provider, err := gemini.NewModel("gemini-3-flash", "fixture prompt")
	require.NoError(t, err)
	replies := make(chan string, 1)
	b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: daily.Logger(), model: provider,
		reply: func(_ context.Context, _ incoming, content string) error {
			replies <- content
			return nil
		},
	}
	q, closeInbox := b.startInbox(ctx)
	defer closeInbox()
	require.NoError(t, b.receiver(q)(ctx, fixtureEvent(t)))
	q.workers.Wait()
	require.JSONEq(t, richText("fixture answer"), receive(t, replies))

	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	raw, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var turnID, requestID string
	var frames int
	var finished bool
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Message   string `json:"msg"`
			TurnID    string `json:"turn_id"`
			RequestID string `json:"request_id"`
			Sequence  int    `json:"sequence"`
			Outcome   string `json:"outcome"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		switch row.Message {
		case "model request dispatch":
			assert.Empty(t, requestID)
			turnID, requestID = row.TurnID, row.RequestID
		case "model stream frame":
			frames++
			assert.Equal(t, frames, row.Sequence)
		case "model request finished":
			finished = true
			assert.Equal(t, "success", row.Outcome)
		default:
			continue
		}
		assert.NotEmpty(t, turnID)
		assert.NotEmpty(t, requestID)
		assert.Equal(t, turnID, row.TurnID)
		assert.Equal(t, requestID, row.RequestID)
	}
	assert.Equal(t, 3, frames)
	assert.True(t, finished)
}
