package feishu

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestFeishuQueueFileLogDistinguishesAdmissionFromDuplicate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	entered := make(chan incoming, 4)
	release := make(chan struct{})
	q := newInbox(ctx, fixtureConfig, func(ctx context.Context, in incoming) {
		entered <- in
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	defer q.close()
	b := bot{cfg: fixtureConfig}
	accept := b.receiver(q)
	original, duplicate := fixtureEvent(t), fixtureEvent(t)
	const content = "synthetic-queue-body-not-for-logs"
	original.Event.Message.Content = new(`{"text":"` + content + `"}`)
	duplicate.Event.Message.Content = original.Event.Message.Content
	id, chat := value(original.Event.Message.MessageId), value(original.Event.Message.ChatId)
	require.NoError(t, accept(t.Context(), original))
	require.Equal(t, id, receive(t, entered).id)
	require.NoError(t, accept(t.Context(), duplicate))
	close(release)
	q.workers.Wait()
	// Completed IDs remain deduplicated within the existing redelivery window.
	require.NoError(t, accept(t.Context(), duplicate))
	q.workers.Wait()
	assert.Empty(t, entered)

	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var events []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), content)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row struct {
				Message string `json:"msg"`
				Chat    string `json:"chat_id"`
				ID      string `json:"message_id"`
				Stage   string `json:"stage"`
				Outcome string `json:"outcome"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row.Message == "Feishu message queue" {
				assert.Equal(t, chat, row.Chat)
				assert.Equal(t, id, row.ID)
				events = append(events, row.Stage+":"+row.Outcome)
			}
		}
	}
	assert.Equal(t, []string{"admission:enqueued", "dispatch:handler_started", "admission:duplicate_skipped", "admission:duplicate_skipped"}, events)
}
