package telegram

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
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

func TestPollingTopicIsolationAndOrder(t *testing.T) {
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
	}
	// A normal reply in General may carry a thread ID without is_topic_message.
	// It must share General history and not send that stray ID back to Telegram.
	for _, upd := range messages {
		if upd.Message.ID == 15 {
			upd.Message.MessageThreadID = 777
		}
	}
	var polls atomic.Int64
	replies := make(chan sent, 12)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		respond := func(result any) { _ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result}) }
		switch r.URL.Path {
		case "/bot100:test/getMe":
			respond(models.User{ID: 100, IsBot: true, FirstName: "FlashClaw", Username: "flashclaw_test_bot"})
		case "/bot100:test/getUpdates":
			if polls.Add(1) == 1 {
				respond(messages)
				return
			}
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Millisecond):
				respond([]models.Update{})
			}
		case "/bot100:test/sendMessage":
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
			payload.Text = r.FormValue("text")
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
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	release := make(chan struct{})
	provider := modelFunc(func(ctx context.Context, m []conversation.Message) (string, error) {
		if m[len(m)-1].Content == "a first" {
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
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, "100:test", chatID, userID, provider, slog.New(slog.NewTextHandler(io.Discard, nil)), bot.WithServerURL(srv.URL))
	}()
	next := func() sent {
		t.Helper()
		select {
		case got := <-replies:
			return got
		case err := <-done:
			t.Fatalf("bot exited early: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for reply")
		}
		return sent{}
	}
	seen := map[int]sent{}
	var ids []int
	add := func(got sent) {
		if got.ChatID != chatID || got.Reply.ID < 11 || got.Reply.ID > 15 {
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
	for len(seen) < 5 {
		add(next())
	}
	for _, tt := range []struct {
		id, thread int
		text       string
	}{
		{11, 10, "a first"}, {12, 10, "a first | a second"}, {13, 20, "b first"},
		{14, 0, "general first"}, {15, 0, "general first | general second"},
	} {
		got := seen[tt.id]
		if got.Text != tt.text || (tt.thread == 0 && got.Thread != nil) || (tt.thread != 0 && (got.Thread == nil || *got.Thread != tt.thread)) {
			t.Errorf("reply to %d: %+v, want thread %d text %q", tt.id, got, tt.thread, tt.text)
		}
	}
	if slices.Index(ids, 11) > slices.Index(ids, 12) || slices.Index(ids, 14) > slices.Index(ids, 15) {
		t.Fatalf("in-topic order broken: %v", ids)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("bot did not stop")
	}
	select {
	case got := <-replies:
		t.Fatalf("extra reply: %+v", got)
	default:
	}
}

func update(id int64, msgID, thread int, chatID, userID int64, text string) models.Update {
	return models.Update{ID: id, Message: &models.Message{
		ID: msgID, MessageThreadID: thread, IsTopicMessage: thread != 0,
		From: &models.User{ID: userID}, Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup}, Text: text,
	}}
}
