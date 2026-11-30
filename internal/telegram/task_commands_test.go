package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
)

func taskUpdate(id int64, thread int, owner tasks.Owner, text string) models.Update {
	u := commandUpdate(id, thread, owner.ChatID, owner.UserID, text)
	if end := strings.IndexFunc(text, unicode.IsSpace); end >= 0 {
		u.Message.Entities[0].Length = end
	}
	return u
}

func TestTelegramTaskCommandRouting(t *testing.T) {
	owner := tasks.Owner{ChatID: -1002020, UserID: 710}
	for _, tc := range []struct {
		name, text string
		edit       func(*models.Update)
		command    commandName
		input      string
		id         int64
		general    bool
		usage      bool
	}{
		{name: "launch", text: "/task_start@FlashClaw_Alias_Bot 检查项目 🧪", command: commandTaskStart, input: "检查项目 🧪"},
		{name: "Unicode delimiter and UTF-16 formatting in the argument", text: "/task_start@FlashClaw_Test_Bot\u00a0🧪 检查", command: commandTaskStart, input: "🧪 检查",
			edit: func(u *models.Update) {
				u.Message.Entities = append(u.Message.Entities, models.MessageEntity{
					Type: models.MessageEntityTypeBold, Offset: len(utf16.Encode([]rune("/task_start@FlashClaw_Test_Bot\u00a0🧪 "))), Length: 2,
				})
			}},
		{name: "task status", text: "/task@FLASHCLAW_TEST_BOT 7", command: commandTask, id: 7},
		{name: "cancel task", text: "/task_cancel 7", command: commandTaskCancel, id: 7},
		{name: "General list", text: "/tasks", command: commandTasks, general: true,
			edit: func(u *models.Update) { u.Message.MessageThreadID = 1 }},
		{name: "missing launch text", text: "/task_start", command: commandTaskStart, usage: true},
		{name: "nested command with entity", text: "/task_start 检查 /new", command: commandTaskStart, usage: true,
			edit: func(u *models.Update) {
				u.Message.Entities = append(u.Message.Entities, models.MessageEntity{Type: models.MessageEntityTypeBotCommand, Offset: 15, Length: 4})
			}},
		{name: "literal nested command", text: "/task_start 检查\n /task_cancel 7", command: commandTaskStart, usage: true},
		{name: "nested command after astral rune", text: "/task_start 🧪 /new", command: commandTaskStart, usage: true,
			edit: func(u *models.Update) {
				u.Message.Entities = append(u.Message.Entities, models.MessageEntity{
					Type: models.MessageEntityTypeBotCommand, Offset: len(utf16.Encode([]rune("/task_start 🧪 "))), Length: 4,
				})
			}},
		{name: "invisible nested command", text: "/task_start 检查 \u200b/task_cancel 7", command: commandTaskStart, usage: true},
		{name: "control in launch text", text: "/task_start 执行\x00操作", command: commandTaskStart, usage: true},
		{name: "only nested command", text: "/task_start /new", command: commandTaskStart, usage: true},
		{name: "overlong launch request", text: "/task_start " + strings.Repeat("测", 1400), command: commandTaskStart, usage: true},
		{name: "zero ID", text: "/task 0", command: commandTask, usage: true},
		{name: "nondecimal ID", text: "/task +7", command: commandTask, usage: true},
		{name: "overflow ID", text: "/task_cancel 9223372036854775808", command: commandTaskCancel, usage: true},
		{name: "extra status arguments", text: "/task 7\n执行其他操作", command: commandTask, usage: true},
		{name: "extra list arguments", text: "/tasks ignore", command: commandTasks, usage: true},
		{name: "wrong username", text: "/task_start@other_bot 检查"},
		{name: "unknown prefix", text: "/task_starting 检查"},
		{name: "unknown command with invisible prefix", text: "\u00a0\ufeff/other 检查"},
		{name: "spaced launch without a leading entity", text: "\u2003/task_start 检查"},
		{name: "command mention in prose", text: "看看 /task_start 的用法", input: "看看 /task_start 的用法"},
		{name: "shortened entity", text: "/task_starting 检查",
			edit: func(u *models.Update) { u.Message.Entities[0].Length = len("/task_start") }},
		{name: "not a slash", text: "!task_start 检查"},
		{name: "missing entity", text: "/task_start 检查",
			edit: func(u *models.Update) { u.Message.Entities = nil }},
		{name: "forwarded launch", text: "/task_start 检查",
			edit: func(u *models.Update) { u.Message.ForwardOrigin = &models.MessageOrigin{} }},
		{name: "forwarded cancel", text: "/task_cancel 7",
			edit: func(u *models.Update) { u.Message.IsAutomaticForward = true }},
		{name: "via bot", text: "/task_start 检查",
			edit: func(u *models.Update) { u.Message.ViaBot = &models.User{ID: 23, IsBot: true} }},
		{name: "anonymous", text: "/task_start 检查",
			edit: func(u *models.Update) { u.Message.SenderChat = &u.Message.Chat }},
		{name: "forged formatted command", text: "/task_start 检查",
			edit: func(u *models.Update) {
				u.Message.Entities = append(u.Message.Entities, models.MessageEntity{Type: models.MessageEntityTypeBlockquote, Length: 14})
			}},
		{name: "edited message", text: "/task_start 检查",
			edit: func(u *models.Update) { u.EditedMessage, u.Message = u.Message, nil }},
		{name: "unauthorized user", text: "/task 7",
			edit: func(u *models.Update) { u.Message.From.ID++ }},
		{name: "unauthorized launch", text: "/task_start 检查",
			edit: func(u *models.Update) { u.Message.From.ID++ }},
		{name: "wrong chat", text: "/tasks",
			edit: func(u *models.Update) { u.Message.Chat.ID-- }},
		{name: "bot sender", text: "/task_cancel 7",
			edit: func(u *models.Update) { u.Message.From.IsBot = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got incoming
			var key conversation.Key
			var routed bool
			enqueue := func(_ *bot.Bot, u *models.Update, cmd commandName) {
				key, got, routed = route(u.Message, owner.ChatID, owner.UserID, cmd)
			}
			opts := contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
				t.Errorf("unexpected Telegram method %s", method)
				w.WriteHeader(http.StatusBadRequest)
			})
			b, err := bot.New(contextTestToken, append(opts, bot.WithNotAsyncHandlers(),
				bot.WithDefaultHandler(func(_ context.Context, b *bot.Bot, u *models.Update) { enqueue(b, u, "") }))...)
			if err != nil {
				t.Fatal(err)
			}
			registerCommands(b, taskCommands, enqueue)
			u := taskUpdate(100, 42, owner, tc.text)
			if tc.edit != nil {
				tc.edit(&u)
			}
			b.ProcessUpdate(t.Context(), &u)
			if routed != (tc.command != "" || tc.input != "") || got.command != tc.command ||
				got.text != tc.input || got.taskID != tc.id || (got.commandUsage != "") != tc.usage {
				t.Fatalf("routed=%t item=%+v", routed, got)
			}
			thread := 42
			if tc.general {
				thread = 0
			}
			if routed && key != (conversation.Key{ChatID: owner.ChatID, ThreadID: thread}) {
				t.Fatalf("task scope = %+v", key)
			}
		})
	}
}

type taskDelivery struct {
	sent
	method string
}

func TestTaskReplyRequiresTelegramConfirmation(t *testing.T) {
	scope := tasks.Scope{Owner: tasks.Owner{ChatID: -1002020, UserID: 710}, ThreadID: 42}
	mockRejected := `{"ok":false,"error_code":403,"description":"fixture upstream error"}`
	mockAccepted := `{"ok":true,"result":{"message_id":77}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"success", http.StatusOK, mockAccepted, true},
		{"malformed confirmation", http.StatusOK, `{"ok":true,"result":{"message_id":"invalid"}}`, false},
		{"missing confirmation", http.StatusOK, `{"ok":true,"result":null}`, false},
		{"HTTP rejection", http.StatusForbidden, mockRejected, false},
		{"HTTP rejection with misleading success JSON", http.StatusServiceUnavailable, mockAccepted, false},
		{"oversized response", http.StatusOK, strings.Repeat(" ", maxSmallAPIResponse+1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				calls++
				var preview models.LinkPreviewOptions
				err := json.Unmarshal([]byte(r.FormValue("link_preview_options")), &preview)
				if method != "sendMessage" || r.FormValue("chat_id") != fmt.Sprint(scope.ChatID) ||
					r.FormValue("message_thread_id") != "42" || err != nil || preview.IsDisabled == nil || !*preview.IsDisabled ||
					r.FormValue("parse_mode") != "" {
					t.Errorf("unexpected task send method or fields: %s %+v", method, r.MultipartForm.Value)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			b, err := bot.New(contextTestToken, opts...)
			if err != nil {
				t.Fatal(err)
			}
			err = sendTaskReply(t.Context(), b, scope, "结果 · https://forge.example.invalid/repo/pulls/1")
			if (err == nil) != tc.ok || calls != 1 {
				t.Fatalf("send acknowledgement err=%v, calls=%d", err, calls)
			}
		})
	}
}

type taskBotFixture struct {
	updates chan []models.Update
	sends   chan taskDelivery
	stop    func()
}

func startTaskBot(t *testing.T, owner tasks.Owner, workspace string, history *sqlite.Store, taskStore tasks.Store, model conversation.Model,
	respond func(http.ResponseWriter, *http.Request, taskDelivery)) *taskBotFixture {
	t.Helper()
	f := &taskBotFixture{updates: make(chan []models.Update, 16), sends: make(chan taskDelivery, 64)}
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		switch method {
		case "getUpdates":
			select {
			case updates := <-f.updates:
				telegramOK(w, updates)
			case <-r.Context().Done():
				telegramOK(w, []models.Update{})
			}
		case "setMyCommands":
			var commands []models.BotCommand
			var names []string
			if err := json.Unmarshal([]byte(r.FormValue("commands")), &commands); err != nil {
				t.Error(err)
			}
			for _, c := range commands {
				names = append(names, c.Command)
			}
			if !slices.Equal(names, []string{"compact", "new", "task_start", "tasks", "task", "task_cancel"}) {
				t.Errorf("task command menu = %v", names)
			}
			var scope struct {
				Type   string `json:"type"`
				ChatID int64  `json:"chat_id"`
				UserID int64  `json:"user_id"`
			}
			if err := json.Unmarshal([]byte(r.FormValue("scope")), &scope); err != nil ||
				scope.Type != "chat_member" || scope.ChatID != owner.ChatID || scope.UserID != owner.UserID {
				t.Errorf("task command scope = %+v, %v", scope, err)
			}
			telegramOK(w, true)
		case "setMessageReaction", "sendChatAction":
			telegramOK(w, true)
		case "sendMessage", "sendRichMessage":
			chat, err := strconv.ParseInt(r.FormValue("chat_id"), 10, 64)
			if err != nil {
				t.Error(err)
			}
			d := taskDelivery{sent: sent{ChatID: chat, Text: r.FormValue("text")}, method: method}
			if raw := r.FormValue("message_thread_id"); raw != "" {
				thread, err := strconv.Atoi(raw)
				if err != nil {
					t.Error(err)
				}
				d.Thread = &thread
			}
			if method == "sendRichMessage" {
				d.Text = testRichMarkdown(t, r.FormValue("rich_message"))
			} else if r.MultipartForm.Value["parse_mode"] != nil || r.MultipartForm.Value["reply_parameters"] != nil {
				t.Error("task message used parse mode or reply metadata")
			}
			f.sends <- d
			if respond != nil {
				respond(w, r, d)
			} else {
				telegramOK(w, map[string]any{"message_id": 99})
			}
		default:
			t.Errorf("unexpected Telegram method %q", method)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, contextTestToken, owner.ChatID, owner.UserID, model, history, taskStore, zap.NewNop(), workspace, opts...)
	}()
	f.stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(6 * time.Second):
			t.Error("task bot did not stop")
		}
	})
	t.Cleanup(f.stop)
	return f
}

func (f *taskBotFixture) expect(t *testing.T, owner tasks.Owner, thread int, method string, parts ...string) taskDelivery {
	t.Helper()
	select {
	case d := <-f.sends:
		if d.method != method || d.ChatID != owner.ChatID ||
			(thread == 0 && d.Thread != nil) || (thread != 0 && (d.Thread == nil || *d.Thread != thread)) {
			t.Fatalf("wrong delivery method or topic: %+v", d)
		}
		for _, part := range parts {
			if !strings.Contains(d.Text, part) {
				t.Fatalf("delivery %q lacks %q", d.Text, part)
			}
		}
		return d
	case <-time.After(9 * time.Second):
		t.Fatalf("no %s delivery in topic %d for %v", method, thread, parts)
		return taskDelivery{}
	}
}

func openTaskBotStore(t *testing.T, path string) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func waitTaskRecord(t *testing.T, store *sqlite.Store, scope tasks.Scope, id int64, check func(tasks.Task) bool) tasks.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		task, err := store.GetTask(ctx, scope, id)
		if err != nil {
			t.Fatal(err)
		}
		if check(task) {
			return task
		}
		select {
		case <-ctx.Done():
			t.Fatalf("task #%d did not reach expected state: %+v", id, task)
		case <-ticker.C:
		}
	}
}

func TestTaskNotificationRecoveryKeepsTopicAndNeverRetriesAttempted(t *testing.T) {
	owner := tasks.Owner{ChatID: -1003030, UserID: 710}
	topic := tasks.Scope{Owner: owner, ThreadID: 42}
	runningTopic := tasks.Scope{Owner: owner, ThreadID: 43}
	general := tasks.Scope{Owner: owner}
	otherUser := tasks.Scope{Owner: tasks.Owner{ChatID: owner.ChatID, UserID: owner.UserID + 1}, ThreadID: topic.ThreadID}
	otherChat := tasks.Scope{Owner: tasks.Owner{ChatID: owner.ChatID - 1, UserID: owner.UserID}, ThreadID: topic.ThreadID}
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	store := openTaskBotStore(t, path)
	ctx := t.Context()
	insert := func(scope tasks.Scope, messageID int, description string) int64 {
		id, err := store.InsertTask(ctx, tasks.Launch{Scope: scope, MessageID: messageID}, description)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	claim := func(id int64) {
		if ok, err := store.ClaimTask(ctx, id, "已保存的阶段"); err != nil || !ok {
			t.Fatalf("claim #%d = %t, %v", id, ok, err)
		}
	}
	const link = "https://forge.example.invalid/repo/pulls/37"
	finish := func(id int64) {
		claim(id)
		if err := store.FinishTask(ctx, id, tasks.Outcome{Status: tasks.Succeeded, ResultURL: link}); err != nil {
			t.Fatal(err)
		}
	}
	attempt := func(id int64) {
		if ok, err := store.AttemptTaskNotification(ctx, owner, id); err != nil || !ok {
			t.Fatalf("attempt #%d = %t, %v", id, ok, err)
		}
	}
	queued := insert(topic, 100, "先前排队")
	running := insert(runningTopic, 100, "先前运行")
	claim(running)
	if task, err := store.RequestTaskCancel(ctx, runningTopic, running); err != nil || !task.CancelRequested {
		t.Fatalf("seed cancellation = %+v, %v", task, err)
	}
	pending := insert(general, 101, "待通知结果")
	finish(pending)
	attempted := insert(topic, 101, "上次送达未确认")
	finish(attempted)
	attempt(attempted)
	confirmed := insert(topic, 102, "上次已发送")
	finish(confirmed)
	attempt(confirmed)
	if err := store.ConfirmTaskNotification(ctx, owner, confirmed); err != nil {
		t.Fatal(err)
	}
	unauthorized := insert(otherUser, 100, "旧白名单任务")
	otherUserPending := insert(otherUser, 101, "旧白名单结果")
	finish(otherUserPending)
	foreign := insert(otherChat, 100, "其他聊天结果")
	finish(foreign)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openTaskBotStore(t, path)
	workspace := t.TempDir()
	notModel := modelFunc(func(context.Context, []conversation.Message) (string, error) {
		t.Error("recovery or a task query called the model")
		return "", errors.New("unexpected model call")
	})
	f := startTaskBot(t, owner, workspace, store, store, notModel, func(w http.ResponseWriter, _ *http.Request, d taskDelivery) {
		if strings.HasPrefix(d.Text, fmt.Sprintf("后台任务 #%d · 已中断", running)) {
			// An ambiguous send. The dispatcher must never retry or fall back to General.
			telegramOK(w, nil)
		} else {
			telegramOK(w, map[string]any{"message_id": 99})
		}
	})
	f.expect(t, owner, topic.ThreadID, "sendMessage", fmt.Sprintf("#%d · 已中断", queued), "先前排队")
	f.expect(t, owner, runningTopic.ThreadID, "sendMessage", fmt.Sprintf("#%d · 已中断", running), "已保存的阶段")
	f.expect(t, owner, 0, "sendMessage", fmt.Sprintf("#%d · 已成功", pending), link)
	waitTaskRecord(t, store, general, pending, func(task tasks.Task) bool { return task.Notification == tasks.NotificationSent })
	for _, tc := range []struct {
		scope        tasks.Scope
		id           int64
		status       tasks.Status
		notification tasks.Notification
	}{
		{topic, queued, tasks.Interrupted, tasks.NotificationSent},
		{runningTopic, running, tasks.Interrupted, tasks.NotificationAttempting},
		{topic, attempted, tasks.Succeeded, tasks.NotificationAttempting},
		{topic, confirmed, tasks.Succeeded, tasks.NotificationSent},
		{otherUser, unauthorized, tasks.Queued, "none"},
		{otherUser, otherUserPending, tasks.Succeeded, tasks.NotificationPending},
		{otherChat, foreign, tasks.Succeeded, tasks.NotificationPending},
	} {
		got, err := store.GetTask(ctx, tc.scope, tc.id)
		if err != nil || got.Status != tc.status || got.Notification != tc.notification || got.CancelRequested {
			t.Fatalf("recovered #%d = %+v, %v", tc.id, got, err)
		}
	}
	f.stop()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openTaskBotStore(t, path)
	f = startTaskBot(t, owner, workspace, store, store, notModel, nil)
	f.updates <- []models.Update{
		taskUpdate(110, topic.ThreadID, owner, fmt.Sprintf("/task %d", running)),
		taskUpdate(111, runningTopic.ThreadID, owner, fmt.Sprintf("/task %d", running)),
	}
	f.expect(t, owner, topic.ThreadID, "sendMessage", "本话题未找到该任务")
	f.expect(t, owner, runningTopic.ThreadID, "sendMessage", "已中断", "已尝试，送达未确认")
	select {
	case d := <-f.sends:
		t.Fatalf("unexpected send after restart: %+v", d)
	case <-time.After(1100 * time.Millisecond):
	}
}
