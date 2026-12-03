package telegram

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
)

func TestShutdownFinishesValidatedReplyAndDropsQueuedOnlyTopic(t *testing.T) {
	testCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	work, stop := context.WithCancelCause(testCtx)
	defer stop(nil)
	ctx := conversation.WithShutdownGrace(work, testCtx)
	files := recoveryFiles{directory: filepath.Join(t.TempDir(), "markers"), userID: 6}
	ctx = WithRecoveryDirectory(ctx, files.directory, files.userID)
	history := &summaryTurnHistory{saved: make(chan conversation.Turn, 1)}
	active := conversation.Key{ChatID: -20, ThreadID: 90}
	idle := conversation.Key{ChatID: -20, ThreadID: 91}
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
			text := r.FormValue("text")
			if method == "sendRichMessage" {
				assert.Len(t, history.saved, 1, "persist before delivery")
				text = testRichMarkdown(t, r.FormValue("rich_message"))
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
		serve(ctx, b, active, activeQueue, provider, history, zap.NewNop(), nil, nil)
	}()
	select {
	case <-requestStarted:
	case <-testCtx.Done():
		t.Fatal("provider request did not start")
	}
	stop(conversation.ErrShutdown)
	close(releaseResponse)
	// This worker has queued input but never entered a turn.
	serve(ctx, b, idle, idleQueue, provider, history, zap.NewNop(), nil, nil)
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
		{"sendMessage", "91", "🟠 已丢弃消息「  一二三四五六…」\n🟠 已丢弃消息「文件」"},
	}, []message{<-messages, <-messages})
	markers, err := files.listAuthorized(map[int64]*messagePacer{-20: {}})
	require.NoError(t, err)
	require.Len(t, markers, 1)
	assert.Equal(t, idle, markers[0].key)
	assert.Equal(t, 303, markers[0].progress.MessageID)
}

func TestShutdownDiscardOrdersSelectedHandoffAndAlbumMembers(t *testing.T) {
	lifetime, cancel := context.WithCancel(t.Context())
	defer cancel()
	queue := newTopicInbox()
	queue.lifetime = lifetime
	now := time.Now()
	items := []incoming{
		{text: "selected"},
		{text: "handoff"},
		{messageID: 99, albumGroup: "fixture", albumKind: "photo", attachment: &attachment{kind: "photo", caption: "😀abcdefg"}},
		{command: commandNew, dropPreview: "/new"},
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
	assert.Empty(t, queue.drainFollowUps(maxFollowUps, nil))
	assert.Equal(t, []string{
		"🟠 已丢弃消息「selected」",
		"🟠 已丢弃消息「handoff」",
		"🟠 已丢弃消息「😀abcdefg」",
		"🟠 已丢弃消息「/new」",
		"🟠 已丢弃消息「图片」",
	}, queue.discardStopped(selected))
	assert.Empty(t, queue.discardStopped(incoming{}))
}
