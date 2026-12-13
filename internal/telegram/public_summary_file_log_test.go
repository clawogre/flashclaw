package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

func TestTelegramPublicSummaryFileLogDelivery(t *testing.T) {
	for _, edit := range []bool{false, true} {
		name := "queued summary after failed send"
		if edit {
			name = "edit receipt with wrong message ID"
		}
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			key := reasoningSummaryTestTopic
			synctest.Test(t, func(t *testing.T) {
				// The file sink and its maintenance goroutine must share the test clock.
				daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
				require.NoError(t, err)
				defer func() { assert.NoError(t, daily.Close()) }()
				ctx := servicelog.WithLogger(t.Context(), daily.Logger())
				release := make(chan struct{})
				b, calls := newReasoningSummaryTestBot(t, func(ctx context.Context, method string) (int, string, error) {
					if edit {
						id := 10
						if method == "editMessageText" {
							id = 11
						}
						return http.StatusOK, fmt.Sprintf(`{"ok":true,"result":{"message_id":%d,"message_thread_id":%d,"chat":{"id":%d}}}`, id, key.ThreadID, key.ChatID), nil
					}
					select {
					case <-release:
					case <-ctx.Done():
						return 0, "", ctx.Err()
					}
					return http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"synthetic rejection"}`, nil
				})
				progress := startTurnProgress(ctx, b, key)
				progress.reportSummary("synthetic first summary body")
				nextReasoningSummaryCall(t, calls, "sendRichMessage")
				progress.reportSummary("synthetic second summary body")
				close(release)
				if edit {
					form := nextReasoningSummaryCall(t, calls, "editMessageText")
					assert.Equal(t, "10", form.Get("message_id"))
				}
				synctest.Wait()
				progress.finish()
				noReasoningSummaryCall(t, calls)
			})
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			var ids []string
			deliveries := make(map[string][]map[string]any)
			for _, path := range paths {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.NotContains(t, string(data), "summary body")
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					if line == "" {
						continue
					}
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row["msg"] != "public summary" {
						continue
					}
					id, _ := row["summary_id"].(string)
					require.NotEmpty(t, id)
					if row["stage"] == "presentation" && row["outcome"] == "queued" {
						ids = append(ids, id)
					} else if row["stage"] == "delivery" {
						deliveries[id] = append(deliveries[id], row)
					}
				}
			}
			require.Len(t, ids, 2)
			require.NotEqual(t, ids[0], ids[1])
			first, second := deliveries[ids[0]], deliveries[ids[1]]
			require.Len(t, first, 3)
			assert.Equal(t, "submitted", first[0]["outcome"])
			assert.Equal(t, "attempted", first[1]["outcome"])
			if !edit {
				assert.Equal(t, "unconfirmed", first[2]["outcome"])
				assert.Equal(t, "api_error", first[2]["reason"])
				for _, field := range []string{"receipt_message_id", "receipt_chat_id", "receipt_thread_id"} {
					assert.NotContains(t, first[2], field)
				}
				require.Len(t, second, 1)
				assert.Equal(t, "skipped", second[0]["outcome"])
				assert.Equal(t, "page_delivery_failed", second[0]["reason"])
				return
			}
			assert.Equal(t, "acknowledged", first[2]["outcome"])
			require.Len(t, second, 3)
			assert.Equal(t, "attempted", second[1]["outcome"])
			assert.Equal(t, "edit", second[2]["delivery_operation"])
			assert.Equal(t, "unconfirmed", second[2]["outcome"])
			assert.Equal(t, "receipt_message_mismatch", second[2]["reason"])
			assert.EqualValues(t, 10, second[2]["expected_message_id"])
			assert.EqualValues(t, 11, second[2]["receipt_message_id"])
			assert.EqualValues(t, key.ChatID, second[2]["receipt_chat_id"])
			assert.EqualValues(t, key.ThreadID, second[2]["receipt_thread_id"])
		})
	}
}

func TestTelegramSummaryFileLogDistinguishesQueueAndRequestCancellation(t *testing.T) {
	for name, queued := range map[string]bool{"queued": true, "at SDK": false} {
		t.Run(name, func(t *testing.T) {
			key := reasoningSummaryTestTopic
			rows := canceledTelegramFileEvents(t, queued, key.ChatID, "public summary", "sendRichMessage", func(ctx context.Context, b *bot.Bot) error {
				previous := make(chan struct{})
				progress := startProgressSegment(ctx, b, key, previous, "", false)
				progress.reportSummary("synthetic summary")
				close(previous)
				<-ctx.Done()
				return ctx.Err()
			})
			var delivery []map[string]any
			for _, row := range rows {
				if row["stage"] == "delivery" {
					delivery = append(delivery, row)
				}
			}
			if queued {
				require.Len(t, delivery, 2)
				assert.Equal(t, "not_attempted", delivery[1]["outcome"])
				assert.Equal(t, "canceled", delivery[1]["reason"])
				assert.EqualValues(t, 0, delivery[1]["delivery_attempt_count"])
			} else {
				require.Len(t, delivery, 3)
				assert.Equal(t, "attempted", delivery[1]["outcome"])
				assert.EqualValues(t, 1, delivery[1]["delivery_attempt"])
				assert.Equal(t, "unconfirmed", delivery[2]["outcome"])
				assert.EqualValues(t, 1, delivery[2]["delivery_attempt_count"])
			}
			assert.Equal(t, "submitted", delivery[0]["outcome"])
		})
	}
}

func TestTelegramSummaryFileLogNumbersActualRetryAttempts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	synctest.Test(t, func(t *testing.T) {
		daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
		require.NoError(t, err)
		defer func() { assert.NoError(t, daily.Close()) }()
		ctx := servicelog.WithLogger(t.Context(), daily.Logger())
		var requests int
		b, calls := newReasoningSummaryTestBot(t, func(context.Context, string) (int, string, error) {
			requests++
			if requests == 1 {
				return http.StatusTooManyRequests, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`, nil
			}
			return http.StatusOK, reasoningSummaryTestOK, nil
		})
		progress := startTurnProgress(ctx, b, reasoningSummaryTestTopic)
		modelCtx := servicelog.WithRequest(progress.observe(ctx))
		require.NotNil(t, servicelog.StartInference(modelCtx, "codex", "responses", "fixture", 0, 0))
		inference := servicelog.StartInference(modelCtx, "codex", "responses", "fixture", 0, 0)
		require.NotNil(t, inference)
		conversation.ReportPublicSummary(modelCtx, "fixture summary", inference.PublicSummary(0))
		nextReasoningSummaryCall(t, calls, "sendRichMessage")
		nextReasoningSummaryCall(t, calls, "sendRichMessage")
		progress.finish()
		noReasoningSummaryCall(t, calls)
	})
	var delivery []map[string]any
	for _, row := range telegramFileEvents(t, dir, "public summary") {
		if row["stage"] == "delivery" {
			delivery = append(delivery, row)
		}
	}
	require.Len(t, delivery, 4)
	assert.Equal(t, "submitted", delivery[0]["outcome"])
	assert.Equal(t, "attempted", delivery[1]["outcome"])
	assert.EqualValues(t, 1, delivery[1]["delivery_attempt"])
	assert.Equal(t, "attempted", delivery[2]["outcome"])
	assert.EqualValues(t, 2, delivery[2]["delivery_attempt"])
	assert.Equal(t, "acknowledged", delivery[3]["outcome"])
	assert.EqualValues(t, 2, delivery[3]["delivery_attempt_count"])
	for _, row := range delivery {
		assert.EqualValues(t, 2, row["attempt"])
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var attemptLines int
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range strings.SplitSeq(string(data), "\n") {
			if strings.Contains(line, `"delivery_attempt":`) && strings.Contains(line, `"msg":"public summary"`) {
				attemptLines++
				assert.Equal(t, 1, strings.Count(line, `"attempt":`))
				assert.Equal(t, 1, strings.Count(line, `"delivery_attempt":`))
			}
		}
	}
	assert.Equal(t, 2, attemptLines)
}
