package telegram

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

// Keep the queue blocked until the operation is canceled, or cancel only
// after the target SDK invocation reached the synthetic transport.
func canceledTelegramFileEvents(t *testing.T, queued bool, chat int64, message, method string,
	send func(context.Context, *bot.Bot) error) []map[string]any {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "log")
	synctest.Test(t, func(t *testing.T) {
		daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
		require.NoError(t, err)
		defer func() { assert.NoError(t, daily.Close()) }()
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		ctx := servicelog.WithLogger(context.WithValue(t.Context(), outboxKey{}, o), daily.Logger())
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if queued {
			blocker := testOutboxOperation(t.Context(), func(ctx context.Context) (*models.Message, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			require.NoError(t, o.enqueue(chat, blocker))
			synctest.Wait()
		}
		calls := make(chan string, 1)
		b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
			calls <- method
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		done := make(chan error, 1)
		go func() { done <- send(ctx, b) }()
		synctest.Wait()
		if queued {
			o.mu.Lock()
			waiting := len(o.chats[chat].waiting)
			o.mu.Unlock()
			require.Equal(t, 1, waiting)
			assert.Empty(t, calls)
		} else {
			select {
			case got := <-calls:
				assert.Equal(t, method, got)
			default:
				t.Fatal("operation did not reach the SDK transport")
			}
		}
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		synctest.Wait()
		assert.Empty(t, calls)
	})
	return telegramFileEvents(t, dir, message)
}

func assertCanceledTelegramFileEvents(t *testing.T, queued bool, attemptedOutcome string, rows []map[string]any) {
	t.Helper()
	if queued {
		require.Len(t, rows, 2)
		assert.Equal(t, "submitted", rows[0]["outcome"])
		assert.Equal(t, "not_attempted", rows[1]["outcome"])
		assert.Equal(t, "canceled", rows[1]["reason"])
		assert.EqualValues(t, 0, rows[1]["attempt_count"])
	} else {
		require.Len(t, rows, 3)
		assert.Equal(t, "submitted", rows[0]["outcome"])
		assert.Equal(t, "attempted", rows[1]["outcome"])
		assert.EqualValues(t, 1, rows[1]["attempt"])
		assert.Equal(t, attemptedOutcome, rows[2]["outcome"])
		assert.EqualValues(t, 1, rows[2]["attempt_count"])
	}
}
