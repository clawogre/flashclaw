package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/timers"
)

type modelFunc func(context.Context, []conversation.Message) (string, error)

func (f modelFunc) Complete(ctx context.Context, m []conversation.Message) (string, error) {
	return f(ctx, m)
}

type emptyContextStore struct{ conversation.ContextStore }

func (emptyContextStore) LoadContext(ctx context.Context, _ conversation.Key) (conversation.ContextState, error) {
	return conversation.ContextState{}, ctx.Err()
}

func (emptyContextStore) BeginUserTurn(ctx context.Context, _ conversation.Key, _ conversation.UserInput, _ string) (int64, error) {
	return 1, ctx.Err()
}

func (emptyContextStore) FinishTurn(ctx context.Context, _ conversation.Key, _ int64, _ string) error {
	return ctx.Err()
}

func (emptyContextStore) FinalizeUnfinishedEpochTurn(ctx context.Context, _ conversation.Key, _ int64) error {
	return ctx.Err()
}

type sent struct {
	ChatID int64  `json:"chat_id"`
	Thread *int   `json:"message_thread_id"`
	Text   string `json:"text"`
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
		case "/bot100:test/setMyCommands", "/bot100:test/setMessageReaction", "/bot100:test/sendChatAction":
			respond(true)
		case "/bot100:test/sendRichMessage", "/bot100:test/sendMessage":
			if err := r.ParseMultipartForm(1 << 16); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer r.MultipartForm.RemoveAll()
			var payload sent
			var err error
			payload.ChatID, err = strconv.ParseInt(r.FormValue("chat_id"), 10, 64)
			assert.NoError(t, err)
			if strings.HasSuffix(r.URL.Path, "/sendRichMessage") {
				payload.Text = testRichMarkdown(t, r.FormValue("rich_message"))
				if strings.HasPrefix(payload.Text, turnErrorHeading) {
					t.Error("system error sent as a model answer")
				}
			} else {
				payload.Text = r.FormValue("text")
				if strings.HasPrefix(payload.Text, "未授权。") {
					respond(map[string]any{"message_id": 99})
					return // Discovery notices have their own routing test.
				}
				var entities []models.MessageEntity
				if err := json.Unmarshal([]byte(r.FormValue("entities")), &entities); err != nil ||
					len(entities) != 1 || entities[0].Type != models.MessageEntityTypePre ||
					entities[0].Offset != 0 || entities[0].Length != len(utf16.Encode([]rune(payload.Text))) {
					t.Errorf("warning must be a single code block covering the full text: %v (decode error: %v)", entities, err)
				}
				assert.Nil(t, r.MultipartForm.Value["parse_mode"], "system error was parsed as Markdown")
			}
			if raw := r.FormValue("message_thread_id"); raw != "" {
				id, err := strconv.Atoi(raw)
				assert.NoError(t, err)
				payload.Thread = &id
			}
			assert.Nil(t, r.MultipartForm.Value["reply_parameters"], "formal reply used quote metadata")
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
		// This fixture stands in for the HTTP transport. Record the same dispatch
		// boundary as a real provider, including responses that end in an error.
		transport, finish, err := conversation.DispatchModelRequest(conversation.InputTransport(ctx))
		if err != nil {
			return "", err
		}
		defer finish()
		current := m[len(m)-1].Content
		switch current {
		case "b fail":
			return "", fmt.Errorf("upstream fixture sk-fixture-secret: %w", codex.ErrProtocol)
		case "b empty":
			return " ", nil
		case "b second":
			m = withoutEmptyImageIDs(m)
			if len(m) != 5 || !reflect.DeepEqual(m[0], conversation.Message{Role: "user", Content: "b first"}) ||
				!reflect.DeepEqual(m[1], conversation.Message{Role: "assistant", Content: "b first"}) {
				t.Errorf("unexpected history before b second: %+v", m)
				return "b second", nil
			}
			for i, text := range []string{"b fail", "b empty"} {
				msg := m[i+2]
				marker, quoted, _ := strings.Cut(msg.Content, "\n\n")
				if msg.Role != "user" || !strings.HasPrefix(marker, "Unfinished historical user input") || quoted != strconv.Quote(text) {
					t.Errorf("unfinished history record = %+v", msg)
				}
			}
			return "b first | b second", nil
		case "a first":
			select {
			case <-release:
			case <-transport.Done():
				return "", transport.Err()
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
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	dir := t.TempDir()
	start := func() (next func() sent, stop func()) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		_, channels := storetest.Open(t, dir)
		done := make(chan struct{})
		var runErr error
		go func() {
			defer close(done)
			runErr = runScopedFixture(ctx, "100:test", []int64{chatID}, userID, provider, channels, logger, dir, "", bot.WithServerURL(srv.URL))
		}()
		stop = sync.OnceFunc(func() {
			cancel()
			select {
			case <-done:
				assert.NoError(t, runErr)
			case <-time.After(time.Second):
				t.Error("bot did not stop")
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
	seen := map[int][]string{}
	count := 0
	add := func(got sent) {
		thread := 0
		if got.Thread != nil {
			thread = *got.Thread
			if thread != 10 && thread != 20 {
				t.Fatalf("unexpected topic: %+v", got)
			}
		}
		if got.ChatID != chatID {
			t.Fatalf("unexpected destination: %+v", got)
		}
		seen[thread] = append(seen[thread], got.Text)
		count++
	}
	for len(seen[20]) == 0 {
		got := next()
		if got.Thread != nil && *got.Thread == 10 {
			t.Fatal("topic A advanced before release")
		}
		add(got)
	}
	close(release)
	for count < 8 {
		add(next())
	}
	for thread, want := range map[int][]string{
		0:  {"general first", "general first | general second"},
		10: {"a first", "a first | a second"},
		20: {"b first",
			loggedTurnErrorNotice(t, logs, "", "codex_protocol"),
			loggedTurnErrorNotice(t, logs, "", "model_error"), "b first | b second"},
	} {
		if !slices.Equal(seen[thread], want) {
			t.Errorf("topic %d replies = %q, want %q", thread, seen[thread], want)
		}
	}
	assertNoExtraReply := func() {
		t.Helper()
		select {
		case got := <-replies:
			t.Fatalf("extra reply: %+v", got)
		default:
		}
	}
	// Acknowledgments are emitted after HTTP success, not when the request
	// starts, so wait for the last response acknowledgment before stopping.
	waitForAcknowledgments := func(want int) {
		t.Helper()
		deadline := time.NewTimer(time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for logs.FilterMessage("Telegram reply acknowledged").Len() < want {
			select {
			case <-tick.C:
			case <-deadline.C:
				t.Fatalf("missing Telegram acknowledgments, wanted %d", want)
			}
		}
	}
	waitForAcknowledgments(8)
	stop()
	assertNoExtraReply()
	assert.Equal(t, 2, logs.FilterMessage("Telegram reply acknowledged").FilterField(zap.String("kind", "system_error")).Len(), "expected two acknowledged system error notices")
	assert.Equal(t, 1, logs.FilterMessage("turn failed").FilterField(zap.String("reason", "codex_protocol")).
		FilterField(zap.String("protocol_reason", "unspecified")).Len(), "expected one classified protocol failure")
	assert.Equal(t, 1, logs.FilterMessage("turn failed").
		FilterField(zap.String("error", "upstream fixture sk-fixture-secret: "+codex.ErrProtocol.Error())).Len())

	// Start a fresh polling run against the same file, with no in-memory session.
	restartBatch.Store(true)
	next, stop = start()
	got := next()
	if got.ChatID != chatID || got.Thread == nil || *got.Thread != 10 || got.Text != "a first | a second | a after restart" {
		t.Fatalf("restart did not resume persisted history: %+v", got)
	}
	waitForAcknowledgments(9)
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

func runScopedFixture(ctx context.Context, token string, chats []int64, user int64, model conversation.Model, storage *sqlite.Channels, logger *zap.Logger, workspace, dataDir string, opts ...bot.Option) error {
	ctx, stop := timers.WithScheduler(ctx, time.Now(), logger)
	defer stop()
	return RunScoped(ctx, token, chats, user, model, storage, logger, workspace, dataDir, opts...)
}
