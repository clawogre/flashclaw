package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/turnprogress"
)

type recoveryLogRow struct {
	Message          string `json:"msg"`
	Stage            string `json:"stage"`
	Outcome          string `json:"outcome"`
	Chat             string `json:"chat_id"`
	Thread           string `json:"thread_id"`
	MessageID        string `json:"message_id"`
	TurnID           string `json:"resume_turn_id"`
	Checkpoint       string `json:"checkpoint"`
	Reason           string `json:"reason"`
	ConfirmedLines   int    `json:"confirmed_lines"`
	UnconfirmedLines int    `json:"unconfirmed_lines"`
}

func openRecoveryLog(t *testing.T) (context.Context, func() []recoveryLogRow) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	return servicelog.WithLogger(t.Context(), daily.Logger()), func() []recoveryLogRow {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
		require.NoError(t, err)
		var rows []recoveryLogRow
		for _, path := range paths {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
				if line == "" {
					continue
				}
				var row recoveryLogRow
				require.NoError(t, json.Unmarshal([]byte(line), &row))
				if row.Message == "restart recovery" {
					rows = append(rows, row)
				}
			}
		}
		return rows
	}
}

func TestRecoveryFileLogShowsTelegramTurnRejectedAfterDispatch(t *testing.T) {
	ctx, read := openRecoveryLog(t)
	key := conversation.Key{ChatID: -200, ThreadID: 42}
	logger := zap.NewNop()
	state, _ := recoveryFixture(conversation.RecoveryProgress{MessageID: "505", Text: "previous progress"})
	state.LogScope = []zap.Field{zap.String("chat_id", fmt.Sprint(key.ChatID)), zap.String("thread_id", fmt.Sprint(key.ThreadID))}
	checks := 0
	authorized := func(context.Context) bool {
		checks++
		return checks <= 3 // Allow shared claim, notice and dispatch, but not the channel's last check.
	}
	ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{state: state, authorized: authorized})
	b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
		assert.Equal(t, "sendChatAction", method)
		telegramOK(w, true)
	})...)
	require.NoError(t, err)
	var requests atomic.Int32
	provider := modelFunc(func(context.Context, []conversation.Message) (string, error) {
		requests.Add(1)
		return "unexpected reply", nil
	})
	history := openTestTopic(t, key).History
	session := conversation.New(provider, history, key)
	state.Resume(ctx, logger, authorized, func(_ context.Context, previous conversation.RecoveryProgress) (conversation.RecoveryProgress, error) {
		return previous, nil
	}, func(ctx context.Context) {
		serveTurn(ctx, b, key, session, newTopicInbox(), incoming{restart: true}, logger, nil, nil)
	})
	assert.Equal(t, 4, checks)
	assert.Zero(t, requests.Load())
	rows := read()
	var steps []string
	for _, row := range rows {
		steps = append(steps, row.Stage+":"+row.Outcome)
		assert.Equal(t, "-200", row.Chat)
		assert.Equal(t, "42", row.Thread)
	}
	require.Equal(t, []string{"claim:claimed", "restart_notice:acknowledged", "resume_dispatch:dispatched", "resume_turn:skipped"}, steps)
	assert.NotEmpty(t, rows[3].TurnID)
	assert.Equal(t, "before_reply", rows[3].Checkpoint)
	assert.Equal(t, "not_authorized_or_not_owner", rows[3].Reason)
}

func TestRecoveryFileLogSeparatesPartialTelegramShutdownNotice(t *testing.T) {
	ctx, read := openRecoveryLog(t)
	key := conversation.Key{ChatID: -200, ThreadID: 42}
	logger := zap.NewNop()
	const follow = "queued synthetic input was dropped"
	red := shutdownProgressLine
	// The existing page fits the timestamp and shutdown line, but not another line.
	base := strings.Repeat("x", turnProgressMaxUTF16-1-utf16Units(turnprogress.Timestamp(time.Now(), red)))
	shutdown := &topicShutdown{progress: acknowledgedProgress{MessageID: 505, Text: base}}
	methods := make(chan string, 4)
	b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		methods <- method
		body := testProgressText(t, r.MultipartForm.Value)
		switch method {
		case "editMessageText":
			assert.Equal(t, "505", r.FormValue("message_id"))
			assert.Contains(t, body, red)
			assert.NotContains(t, body, follow)
			telegramOK(w, map[string]int{"message_id": 505, "message_thread_id": key.ThreadID})
		case "sendRichMessage":
			assert.Contains(t, body, follow)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"synthetic delivery failure"}`))
		default:
			t.Errorf("unexpected mock API method %s", method)
		}
	})...)
	require.NoError(t, err)
	work, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	work = conversation.WithShutdownGrace(work, ctx)
	state, receipt := recoveryFixture(conversation.RecoveryProgress{})
	state.Interrupted = true
	stop(conversation.ErrShutdown)
	state.Stop(work, []string{follow}, "", logger, func(ctx context.Context, lines []string) conversation.ShutdownNoticeResult {
		return shutdown.publish(ctx, b, key, lines, logger)
	})
	require.Len(t, methods, 2)
	assert.Equal(t, "editMessageText", <-methods)
	assert.Equal(t, "sendRichMessage", <-methods)
	rows := read()
	require.Len(t, rows, 2)
	assert.Equal(t, "save_marker", rows[0].Stage)
	assert.Equal(t, "saved", rows[0].Outcome)
	assert.Equal(t, "shutdown_notice", rows[1].Stage)
	assert.Equal(t, "partially_acknowledged", rows[1].Outcome)
	assert.Equal(t, "505", rows[1].MessageID)
	assert.Equal(t, 1, rows[1].ConfirmedLines)
	assert.Equal(t, 1, rows[1].UnconfirmedLines)
	assert.Equal(t, "505", receipt.MessageID, "the last valid receipt is available for restart")
	assert.Contains(t, receipt.Text, red)
	assert.NotContains(t, receipt.Text, follow)
}
