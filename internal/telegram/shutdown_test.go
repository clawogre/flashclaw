package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestSendShutdownProgressRejectsUnconfirmedReceipts(t *testing.T) {
	key := conversation.Key{ChatID: -1001234, ThreadID: 42}
	for _, tc := range []struct {
		name, method, result string
		id                   int
	}{
		{name: "send to wrong topic", method: "sendRichMessage", result: `{"message_id":505,"message_thread_id":43}`},
		{name: "edit in wrong topic", method: "editMessageText", id: 505, result: `{"message_id":505,"message_thread_id":43}`},
		{name: "edit with missing ID", method: "editMessageText", id: 505, result: `{}`},
		{name: "edit with wrong ID", method: "editMessageText", id: 505, result: `{"message_id":506}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				assert.Equal(t, tc.method, method)
				assert.Equal(t, "-1001234", r.FormValue("chat_id"))
				if tc.id == 0 {
					assert.Equal(t, "42", r.FormValue("message_thread_id"))
					assert.NotContains(t, r.MultipartForm.Value, "message_id")
				} else {
					assert.Equal(t, strconv.Itoa(tc.id), r.FormValue("message_id"))
					assert.NotContains(t, r.MultipartForm.Value, "message_thread_id")
				}
				assert.Equal(t, "> `08:12:34` "+shutdownProgressLine, testProgressMarkdown(t, r.MultipartForm.Value))
				telegramOK(w, json.RawMessage(tc.result))
			})...)
			require.NoError(t, err)

			progress, err := sendShutdownProgress(t.Context(), b, key, tc.id, "08:12:34 "+shutdownProgressLine, progressFormatting{})
			require.ErrorIs(t, err, errTelegramUnconfirmed)
			assert.Equal(t, acknowledgedProgress{}, progress)
		})
	}
}

func TestShutdownFinishesValidatedReplyAndDropsQueuedOnlyTopic(t *testing.T) {
	testCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	work, stop := context.WithCancelCause(testCtx)
	defer stop(nil)
	ctx := conversation.WithShutdownGrace(work, testCtx)
	history := &summaryTurnHistory{saved: make(chan conversation.Turn, 1)}
	active := conversation.Key{ChatID: -20, ThreadID: 90}
	idle := conversation.Key{ChatID: -20, ThreadID: 91}
	activeRecovery, activeReceipt := recoveryFixture(conversation.RecoveryProgress{})
	idleRecovery, idleReceipt := recoveryFixture(conversation.RecoveryProgress{})
	activeCtx := context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{state: activeRecovery})
	idleCtx := context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{state: idleRecovery})
	requestStarted, releaseResponse := make(chan struct{}), make(chan struct{})
	provider, err := model.NewOpenAI("https://model.invalid", "fixture", "fixture", "fixture prompt", &http.Client{
		Transport: replyStatusTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			close(requestStarted)
			select {
			case <-releaseResponse:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
				`{"choices":[{"message":{"role":"assistant","content":"saved final"},"finish_reason":"stop"}]}`,
			))}, nil
		}),
	})
	require.NoError(t, err)
	type message struct {
		method, topic, text string
	}
	messages := make(chan message, 4)
	api := &http.Client{Transport: replyStatusTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		method := filepath.Base(r.URL.Path)
		body := `{"ok":true,"result":true}`
		switch method {
		case "sendChatAction", "setMessageReaction":
		case "sendRichMessage", "sendMessage":
			if err := r.ParseMultipartForm(1 << 16); err != nil {
				return nil, err
			}
			defer r.MultipartForm.RemoveAll()
			text := testDisplayText(t, r.MultipartForm.Value)
			if isProgressRich(r.FormValue("rich_message")) {
				text = progressTextWithoutTimestamps(t, text)
			} else if method == "sendRichMessage" {
				assert.Len(t, history.saved, 1, "persist before delivery")
			}
			select {
			case messages <- message{method, r.FormValue("message_thread_id"), text}:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			body = `{"ok":true,"result":{"message_id":303}}`
		default:
			return nil, errors.New("unexpected synthetic Telegram request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	b, err := bot.New("100:fixture", bot.WithSkipGetMe(), bot.WithServerURL("https://bot.invalid"), bot.WithHTTPClient(time.Second, api))
	require.NoError(t, err)
	activeQueue, idleQueue := newTopicInbox(), newTopicInbox()
	activeQueue.lifetime, idleQueue.lifetime = work, work
	require.True(t, activeQueue.enqueue(incoming{text: "original"}))
	require.True(t, idleQueue.enqueue(incoming{text: "  一二三四五六七八九"}))
	require.True(t, idleQueue.enqueue(incoming{attachment: &attachment{kind: "document", fileName: "private path", id: "opaque ID"}}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(activeCtx, b, active, activeQueue, provider, history, zap.NewNop(), nil, nil)
	}()
	select {
	case <-requestStarted:
	case <-testCtx.Done():
		t.Fatal("provider request did not start")
	}
	stop(conversation.ErrShutdown)
	close(releaseResponse)
	// This worker has queued input but never entered a turn.
	serve(idleCtx, b, idle, idleQueue, provider, history, zap.NewNop(), nil, nil)
	select {
	case <-done:
	case <-testCtx.Done():
		t.Fatal("active worker did not exit")
	}
	require.Len(t, history.saved, 1)
	assert.Equal(t, conversation.Turn{User: "original", Assistant: "saved final"}, <-history.saved)
	require.Len(t, messages, 2)
	assert.ElementsMatch(t, []message{
		{"sendRichMessage", "90", "saved final"},
		{"sendRichMessage", "91", "🟠 已丢弃消息「  一二三四五六…」\n🟠 已丢弃消息「文件」"},
	}, []message{<-messages, <-messages})
	assert.Empty(t, activeReceipt.MessageID)
	_, claimed, err := activeRecovery.Claim(testCtx)
	require.NoError(t, err)
	assert.False(t, claimed)
	assert.Equal(t, "303", idleReceipt.MessageID)
	_, claimed, err = idleRecovery.Claim(testCtx)
	require.NoError(t, err)
	assert.True(t, claimed)
}

func TestShutdownDiscardOrdersSelectedHandoffAndAlbumMembers(t *testing.T) {
	lifetime, cancel := context.WithCancel(t.Context())
	defer cancel()
	queue := newTopicInbox()
	queue.lifetime = lifetime
	now := time.Now()
	u := commandUpdate(1, 42, -1002020, 710, "/compact diagnostic arguments")
	command, ignored := telegramCommand(u.Message, nil)
	require.False(t, ignored)
	_, queuedCommand, ok := route(u.Message, -1002020, 710, contextTestBotID, command, nil)
	require.True(t, ok)
	require.Equal(t, commandCompact, queuedCommand.command)
	queuedCommand.dropPreview = previewInput(u.Message.Text, u.Message.Caption, queuedCommand)
	items := []incoming{
		{text: "selected"},
		{text: "handoff"},
		{text: "durable, will resume", pendingID: 7},
		{messageID: 99, albumGroup: "fixture", albumKind: "photo", attachment: &attachment{kind: "photo", caption: "😀abcdefg"}},
		queuedCommand,
		{messageID: 81, albumGroup: "fixture", albumKind: "photo", attachment: &attachment{kind: "photo"}},
		{ticker: &tickerNotice{}},
		{completion: &shellCompletionNotice{}},
	}
	for _, item := range items {
		require.Equal(t, inboxAccepted, queue.admit(item, now))
	}
	selected := queue.next()
	queue.pending = queue.next()
	cancel()
	assert.False(t, queue.enqueue(incoming{text: "late"}))
	assert.Empty(t, queue.drainFollowUps(nil))
	assert.Equal(t, []string{
		"🟠 已丢弃消息「selected」",
		"🟠 已丢弃消息「handoff」",
		"🟠 已丢弃消息「😀abcdefg」",
		"🟠 已丢弃消息「/compact」",
		"🟠 已丢弃消息「图片」",
	}, queue.discardStopped(selected))
	assert.Empty(t, queue.discardStopped(incoming{}))
}

func TestShutdownMarksInterruptedTopicInSQLite(t *testing.T) {
	const red = "🔴 服务正在退出（v26.12.43）…"
	ctx, cancel := context.WithTimeout(WithBuildVersion(t.Context(), "v26.12.43"), 5*time.Second)
	defer cancel()
	_, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: -200, ThreadID: 42}
	identity := topicIdentity(contextTestBotID, 6, key)
	authorize := authorizeTopics(contextTestBotID, 6, map[int64]bool{key.ChatID: true})
	lane := storetest.Bind(t, channels, identity, key)
	work, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	work = conversation.WithShutdownGrace(work, ctx)
	state := channels.RestartRecovery(identity, authorize)
	work = context.WithValue(work, recoveryWorkKey{}, recoveryWork{state: state})
	queue := newTopicInbox()
	queue.lifetime = work
	require.True(t, queue.enqueue(incoming{text: "interrupted fixture"}))
	started, done := make(chan struct{}), make(chan struct{})
	provider := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
		close(started)
		<-ctx.Done()
		return "", conversation.ErrShutdown
	})
	b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		if method == "sendRichMessage" {
			assert.Equal(t, red, progressTextWithoutTimestamps(t, testProgressText(t, r.MultipartForm.Value)))
			telegramOK(w, map[string]int{"message_id": 505})
			return
		}
		telegramOK(w, true)
	})...)
	require.NoError(t, err)
	go func() {
		defer close(done)
		serve(work, b, key, queue, provider, lane.History, zap.NewNop(), nil, nil)
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("synthetic model did not start")
	}
	stop(conversation.ErrShutdown)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("topic did not finish shutdown")
	}
	pending, err := channels.RestartCandidates(ctx, identity, authorize)
	require.NoError(t, err)
	require.Equal(t, []sqlite.Identity{identity}, pending)
	receipt, claimed, err := state.Claim(ctx)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.Equal(t, "505", receipt.MessageID)
	assert.Equal(t, red, progressTextWithoutTimestamps(t, receipt.Text))
}
