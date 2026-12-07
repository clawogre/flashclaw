package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/storage/sqlite/single/storetest"
)

func TestPollingGroupAllowlistAndAccessNotices(t *testing.T) {
	const owner, guest int64 = 321, 654
	const group, otherGroup, deniedGroup int64 = -1003210, -1003211, -1003212
	workspace := t.TempDir()
	database, channels := storetest.Open(t, workspace)
	key := func(chat int64, thread int) conversation.Key { return conversation.Key{ChatID: chat, ThreadID: thread} }
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		updates := make(chan []models.Update, 1)
		outputs := make(chan contextTestOutput, 16)
		menus := make(chan int64, 3)
		opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
			switch method {
			case "setMyCommands":
				var scope struct {
					Chat int64 `json:"chat_id"`
					User int64 `json:"user_id"`
					Type string
				}
				if err := json.Unmarshal([]byte(r.FormValue("scope")), &scope); err != nil ||
					(scope.Chat < 0 && (scope.User != owner || scope.Type != "chat_member")) ||
					(scope.Chat > 0 && scope.Type != "chat") {
					t.Errorf("unexpected menu scope %+v: %v", scope, err)
				}
				menus <- scope.Chat
				telegramOK(w, true)
			case "getUpdates":
				select {
				case batch := <-updates:
					telegramOK(w, batch)
				case <-r.Context().Done():
					telegramOK(w, []models.Update{})
				}
			default:
				contextTestReply(t, w, r, method, outputs)
			}
		})
		model := modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			if len(messages) != 1 || !strings.HasPrefix(messages[0].Content, "allowed ") {
				t.Errorf("model received unexpected history: %+v", messages)
			}
			return "answer: " + messages[len(messages)-1].Content, nil
		})
		done := make(chan error, 1)
		go func() {
			done <- RunScoped(ctx, contextTestToken, []int64{owner, group, otherGroup}, owner, model, channels, zap.NewNop(), workspace, "", opts...)
		}()
		defer func() {
			cancel()
			assert.NoError(t, <-done)
		}()
		for _, id := range []int64{owner, group, otherGroup} {
			if got := waitTicker(t, ctx, menus); got != id {
				t.Fatalf("menu chat = %d, want %d", got, id)
			}
		}
		private := update(1, 10, 0, owner, owner, "allowed private")
		private.Message.Chat.Type = models.ChatTypePrivate
		groupFile := update(6, 12, 20, group, guest, "")
		groupFile.Message.Document = &models.Document{FileID: "must-not-download"}
		guestPrivate := update(8, 13, 0, guest, guest, "do not process")
		guestPrivate.Message.Chat.Type = models.ChatTypePrivate
		byChat := update(9, 14, 20, group, owner, "anonymous sender")
		byChat.Message.SenderChat = &models.Chat{ID: group}
		service := update(10, 15, 20, group, guest, "")
		service.Message.NewChatMembers = []models.User{{ID: guest}}
		updates <- []models.Update{
			private,
			update(2, 10, 20, group, owner, "allowed group thread"),
			update(3, 10, 0, group, owner, "allowed group General"),
			update(4, 10, 20, otherGroup, owner, "allowed second group"),
			commandUpdate(5, 20, group, guest, "/new@flashclaw_test_bot"),
			groupFile, groupFile,
			update(7, 10, 20, deniedGroup, owner, "do not process"), guestPrivate, byChat, service,
		}
		archive := map[conversation.Key]string{
			key(owner, 0): "allowed private", key(group, 20): "allowed group thread",
			key(group, 0): "allowed group General", key(otherGroup, 20): "allowed second group",
		}
		want := make(map[string]bool)
		outputID := func(k conversation.Key, text, reply string) string {
			return fmt.Sprintf("%d/%d %s | %s", k.ChatID, k.ThreadID, text, reply)
		}
		for k, input := range archive {
			want[outputID(k, "answer: "+input, "")] = true
		}
		want[outputID(key(group, 20), "未授权。你的用户 ID：654；群 ID：-1003210。", `{"message_id":5}`)] = true
		want[outputID(key(group, 20), "未授权。你的用户 ID：654；群 ID：-1003210。", `{"message_id":12}`)] = true
		want[outputID(key(deniedGroup, 20), "未授权。你的用户 ID：321；群 ID：-1003212。", `{"message_id":10}`)] = true
		want[outputID(key(guest, 0), "未授权。你的用户 ID：654；聊天 ID：654。", `{"message_id":13}`)] = true
		for len(want) != 0 {
			out := waitTicker(t, ctx, outputs)
			var k conversation.Key
			if _, err := fmt.Sscan(out.form.Get("chat_id"), &k.ChatID); err != nil {
				t.Fatal(err)
			}
			if thread := out.form.Get("message_thread_id"); thread != "" {
				if _, err := fmt.Sscan(thread, &k.ThreadID); err != nil {
					t.Fatal(err)
				}
			}
			text := out.form.Get("text")
			if out.method == "sendRichMessage" {
				text = testRichMarkdown(t, out.form.Get("rich_message"))
			} else if out.method != "sendMessage" || out.form.Has("parse_mode") {
				t.Fatalf("unexpected discovery format: %v", out)
			}
			id := outputID(k, text, out.form.Get("reply_parameters"))
			if !want[id] {
				t.Fatalf("unexpected output %s", id)
			}
			delete(want, id)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(outputs) != 0 {
			t.Fatal("duplicate or disallowed output")
		}
		for k, input := range archive {
			history := bindTestTopic(t, channels, owner, k).History
			_, rows := loadContextTestTurns(t, history, k)
			checkContextTestArchive(t, rows, []conversation.Turn{{User: input, Assistant: "answer: " + input}})
		}
		for _, k := range []conversation.Key{key(deniedGroup, 20), key(guest, 0)} {
			_, err := lookupTestTopic(ctx, database, owner, k)
			require.ErrorIs(t, err, single.ErrNotFound)
		}
	})
}

func TestRevokedGroupTimersDoNotReturnAfterReauthorization(t *testing.T) {
	const owner, kept, revoked int64 = 321, -1003210, -1003211
	workspace := t.TempDir()
	database, channels := storetest.Open(t, workspace)
	removed := []conversation.Key{{ChatID: revoked}, {ChatID: revoked, ThreadID: 20}}
	retained := []conversation.Key{{ChatID: owner}, {ChatID: kept, ThreadID: 20}}
	cmd := conversation.TickerCommand{Action: "set", Name: "fixture", Description: "check fixture", Interval: "5m", ExpiresIn: "forever"}
	setAt := time.Now().Truncate(time.Second)
	histories := make(map[conversation.Key]*single.TextHistory)
	for _, k := range removed {
		store := bindTestTopic(t, channels, owner, k).History
		histories[k] = store
		appendContextTestTurns(t, store, k, conversation.Turn{User: "archived", Assistant: "archived answer"})
		if _, err := cmd.Execute(t.Context(), store, k, setAt.Add(-6*time.Minute)); err != nil {
			t.Fatal(err)
		}
		scope, err := lookupTestTopic(t.Context(), database, owner, k)
		require.NoError(t, err)
		n, err := database.FireTickers(t.Context(), scope, setAt, 8)
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}
	for _, k := range retained {
		store := bindTestTopic(t, channels, owner, k).History
		histories[k] = store
		if _, err := cmd.Execute(t.Context(), store, k, setAt); err != nil {
			t.Fatal(err)
		}
	}

	if ev, err := histories[removed[1]].AnnounceTickerEvents(t.Context(), removed[1], 1); err != nil || len(ev) != 1 {
		t.Fatalf("seed announced event: %v, %v", ev, err)
	}
	boot := func(t *testing.T, allowed []int64) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		ready := make(chan struct{}, 1)
		opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
			switch method {
			case "setMyCommands":
				telegramOK(w, true)
			case "getUpdates":
				select {
				case ready <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				telegramOK(w, []models.Update{})
			default:
				t.Errorf("unexpected Telegram traffic from a revoked timer: %s", method)
				telegramOK(w, models.Message{ID: 801})
			}
		})
		model := modelFunc(func(context.Context, []conversation.Message) (string, error) {
			t.Error("revoked timer reached the model")
			return "", nil
		})
		done := make(chan error, 1)
		go func() {
			done <- RunScoped(ctx, contextTestToken, allowed, owner, model, channels, zap.NewNop(), workspace, "", opts...)
		}()
		defer func() {
			cancel()
			assert.NoError(t, <-done)
		}()
		waitTicker(t, ctx, ready)
		for _, k := range removed {
			if timers, err := histories[k].ListTickers(ctx, k, setAt); err != nil || len(timers) != 0 {
				t.Fatalf("revoked topic still has timers: %v, %v", timers, err)
			}
			if pending, err := histories[k].HasPendingTickerEvents(ctx, k); err != nil || pending {
				t.Fatalf("revoked topic still has pending events: %v, %v", pending, err)
			}
			_, rows := loadContextTestTurns(t, histories[k], k)
			checkContextTestArchive(t, rows, []conversation.Turn{{User: "archived", Assistant: "archived answer"}})
		}
		for _, k := range retained {
			if timers, err := histories[k].ListTickers(ctx, k, setAt); err != nil || len(timers) != 1 || !timers[0].NextAt.Equal(setAt.Add(5*time.Minute)) {
				t.Fatalf("retained timer changed: %v, %v", timers, err)
			}
		}
	}
	t.Run("revoke on startup", func(t *testing.T) { boot(t, []int64{owner, kept}) })
	t.Run("add back on startup", func(t *testing.T) { boot(t, []int64{owner, kept, revoked}) })
}
