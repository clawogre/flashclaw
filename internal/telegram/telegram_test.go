package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
)

type modelFunc func(context.Context, []conversation.Message) (string, error)

func (f modelFunc) Complete(ctx context.Context, m []conversation.Message) (string, error) {
	return f(ctx, m)
}

type sent struct {
	ChatID int64  `json:"chat_id"`
	Thread *int   `json:"message_thread_id"`
	Text   string `json:"text"`
	Reply  struct {
		ID int `json:"message_id"`
	} `json:"reply_parameters"`
}

func TestPollingWithSQLite(t *testing.T) {
	const chatID int64 = -1001234567890
	const userID int64 = 12345
	messages := []models.Update{
		update(10, 11, 10, chatID, userID, "a first"),
		update(11, 12, 10, chatID, userID, "a second"),
		update(12, 13, 20, chatID, userID, "b first"),
		update(12, 13, 20, chatID, userID, "b first"),
		update(13, 14, 1, chatID, userID, "general first"),
		update(14, 15, 0, chatID, userID, "general second"),
		update(15, 16, 20, chatID, userID+1, "not allowed"),
		update(16, 17, 20, chatID+1, userID, "wrong chat"),
		update(17, 18, 20, chatID, userID, "b fail"),
		update(18, 19, 20, chatID, userID, "b empty"),
		update(19, 20, 20, chatID, userID, "b second"),
	}
	// A normal reply in General may carry a thread ID without is_topic_message.
	// It must share General history and not send that stray ID back to Telegram.
	for _, upd := range messages {
		if upd.Message.ID == 15 {
			upd.Message.MessageThreadID = 777
		}
	}
	var initialBatch, restartBatch atomic.Bool
	replies := make(chan sent, 12)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		respond := func(result any) { _ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result}) }
		switch r.URL.Path {
		case "/bot100:test/getMe":
			respond(models.User{ID: 100, IsBot: true, FirstName: "FlashClaw", Username: "flashclaw_test_bot"})
		case "/bot100:test/getUpdates":
			if initialBatch.CompareAndSwap(false, true) {
				respond(messages)
				return
			}
			if restartBatch.CompareAndSwap(true, false) {
				respond([]models.Update{update(20, 21, 10, chatID, userID, "a after restart")})
				return
			}
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Millisecond):
				respond([]models.Update{})
			}
		case "/bot100:test/setMessageReaction", "/bot100:test/sendChatAction":
			respond(true)
		case "/bot100:test/sendRichMessage":
			if err := r.ParseMultipartForm(1 << 16); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer r.MultipartForm.RemoveAll()
			var payload sent
			var err error
			payload.ChatID, err = strconv.ParseInt(r.FormValue("chat_id"), 10, 64)
			if err != nil {
				t.Error(err)
			}
			payload.Text = testRichMarkdown(t, r.FormValue("rich_message"))
			if raw := r.FormValue("message_thread_id"); raw != "" {
				id, err := strconv.Atoi(raw)
				if err != nil {
					t.Error(err)
				}
				payload.Thread = &id
			}
			if err := json.Unmarshal([]byte(r.FormValue("reply_parameters")), &payload.Reply); err != nil {
				t.Error(err)
			}
			replies <- payload
			respond(map[string]any{"message_id": 99})
		default:
			t.Errorf("unexpected Bot API path: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	release := make(chan struct{})
	provider := modelFunc(func(ctx context.Context, m []conversation.Message) (string, error) {
		switch m[len(m)-1].Content {
		case "b fail":
			return "", errors.New("test model failure")
		case "b empty":
			return " ", nil
		case "a first":
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		var inputs []string
		for _, msg := range m {
			if msg.Role == "user" {
				inputs = append(inputs, msg.Content)
			}
		}
		return strings.Join(inputs, " | "), nil
	})
	path := filepath.Join(t.TempDir(), "state", "history.sqlite3")
	start := func() (next func() sent, stop func()) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		history, err := sqlite.Open(ctx, path)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		done := make(chan struct{})
		var runErr error
		go func() {
			defer close(done)
			runErr = run(ctx, "100:test", chatID, userID, provider, history, zap.NewNop(), bot.WithServerURL(srv.URL))
		}()
		stop = sync.OnceFunc(func() {
			cancel()
			select {
			case <-done:
				if runErr != nil {
					t.Error(runErr)
				}
			case <-time.After(time.Second):
				t.Error("bot did not stop")
			}
			if err := history.Close(); err != nil {
				t.Error(err)
			}
		})
		t.Cleanup(stop)
		next = func() sent {
			t.Helper()
			select {
			case got := <-replies:
				return got
			case <-done:
				t.Fatalf("bot exited early: %v", runErr)
			case <-ctx.Done():
				t.Fatal("timed out waiting for reply")
			}
			return sent{}
		}
		return next, stop
	}
	next, stop := start()
	seen := map[int]sent{}
	var ids []int
	add := func(got sent) {
		if got.ChatID != chatID || got.Reply.ID < 11 || got.Reply.ID > 20 || got.Reply.ID == 16 || got.Reply.ID == 17 {
			t.Fatalf("unexpected destination: %+v", got)
		}
		if _, ok := seen[got.Reply.ID]; ok {
			t.Fatalf("duplicate reply: %+v", got)
		}
		seen[got.Reply.ID] = got
		ids = append(ids, got.Reply.ID)
	}
	for seen[13].Text == "" {
		got := next()
		if got.Reply.ID == 11 || got.Reply.ID == 12 {
			t.Fatal("topic A advanced before release")
		}
		add(got)
	}
	close(release)
	for len(seen) < 8 {
		add(next())
	}
	for _, tt := range []struct {
		id, thread int
		text       string
	}{
		{11, 10, "a first"}, {12, 10, "a first | a second"}, {13, 20, "b first"},
		{14, 0, "general first"}, {15, 0, "general first | general second"},
		{18, 20, "模型暂时没能回复，请稍后重试。"}, {19, 20, "模型暂时没能回复，请稍后重试。"},
		{20, 20, "b first | b second"},
	} {
		got := seen[tt.id]
		if got.Text != tt.text || (tt.thread == 0 && got.Thread != nil) || (tt.thread != 0 && (got.Thread == nil || *got.Thread != tt.thread)) {
			t.Errorf("reply to %d: %+v, want thread %d text %q", tt.id, got, tt.thread, tt.text)
		}
	}
	if slices.Index(ids, 11) > slices.Index(ids, 12) || slices.Index(ids, 14) > slices.Index(ids, 15) {
		t.Fatalf("in-topic order broken: %v", ids)
	}
	assertNoExtraReply := func() {
		t.Helper()
		select {
		case got := <-replies:
			t.Fatalf("extra reply: %+v", got)
		default:
		}
	}
	stop()
	assertNoExtraReply()

	// Start a fresh polling run against the same file, with no in-memory session.
	restartBatch.Store(true)
	next, stop = start()
	got := next()
	if got.ChatID != chatID || got.Reply.ID != 21 || got.Thread == nil || *got.Thread != 10 || got.Text != "a first | a second | a after restart" {
		t.Fatalf("restart did not resume persisted history: %+v", got)
	}
	stop()
	assertNoExtraReply()
}

func update(id int64, msgID, thread int, chatID, userID int64, text string) models.Update {
	return models.Update{ID: id, Message: &models.Message{
		ID: msgID, MessageThreadID: thread, IsTopicMessage: thread != 0,
		From: &models.User{ID: userID}, Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup}, Text: text,
	}}
}

func testRichMarkdown(t *testing.T, raw string) string {
	t.Helper()
	var rich models.InputRichMessage
	if err := json.Unmarshal([]byte(raw), &rich); err != nil || rich.Markdown == "" {
		t.Errorf("invalid rich Markdown payload: %q (decode error: %v)", raw, err)
	}
	return rich.Markdown
}
