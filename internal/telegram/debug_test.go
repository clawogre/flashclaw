package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestDebugSnapshotUTF16Boundary(t *testing.T) {
	const marker = "合成参数😀" + "`<&>"
	s := (*topicInbox)(nil).takeDebugSnapshot(conversation.Key{ChatID: -123, ThreadID: 42}, 99)
	s.ToolName = "read_file"
	prefixUnits := utf16Units(s.sendParams().Text)
	for _, delta := range []int{-1, 0, 1} {
		t.Run(strconv.Itoa(delta), func(t *testing.T) {
			head, tail := `{"path":"`+marker, `"}`
			raw := head + strings.Repeat("a", conversation.MaxTextUnits-prefixUnits-utf16Units(head+tail)+delta) + tail
			s.Args = busyturn.BoundedArgs(raw)
			params := s.sendParams()
			assert.Equal(t, int64(-123), params.ChatID)
			assert.Equal(t, 42, params.MessageThreadID)
			assert.Empty(t, params.ParseMode)
			assert.Equal(t, []models.MessageEntity{{Type: models.MessageEntityTypePre, Length: utf16Units(params.Text)}}, params.Entities)
			if delta > 0 {
				assert.True(t, strings.HasSuffix(params.Text, "\n参数：已省略"))
				assert.NotContains(t, params.Text, marker)
			} else {
				assert.True(t, strings.HasSuffix(params.Text, "\n参数："+raw))
				assert.Equal(t, conversation.MaxTextUnits+delta, utf16Units(params.Text))
			}
			core, logs := observer.New(zap.InfoLevel)
			s.log(zap.New(core))
			entry := logs.All()
			require.Len(t, entry, 1)
			assert.Equal(t, int64(len(raw)), entry[0].ContextMap()["tool_args_bytes"])
			assert.NotContains(t, fmt.Sprint(entry), marker)
		})
	}
}

func TestDebugSnapshotTracksHandoffAndConversation(t *testing.T) {
	q := newTopicInbox()
	key := conversation.Key{ChatID: -123, ThreadID: 42}
	require.True(t, q.enqueue(incoming{messageID: 100, text: "synthetic start"}))
	item, ok := nextTopicItem(t.Context(), q, true, false, zap.NewNop())
	require.True(t, ok)
	q.beginDebugTurn(t.Context(), item.messageID, "synthetic-turn")
	require.True(t, q.enqueue(incoming{messageID: 101, text: "synthetic supplement"}))
	require.Len(t, q.drainFollowUps(nil), 1)
	require.True(t, q.enqueue(incoming{messageID: 102, text: "synthetic next"}))
	require.Equal(t, 102, q.holdNext().messageID)
	q.handoff(incoming{restart: true})
	s := q.takeDebugSnapshot(key, 103)
	assert.Equal(t, 100, s.Turn.StartMessage)
	assert.Equal(t, 101, s.lastMessage.id)
	assert.Equal(t, 1, s.held)
	assert.Zero(t, s.queued)
	assert.Contains(t, s.sendParams().Text, "SQLite 回合 ID：尚未生成")
	assert.Contains(t, s.sendParams().Text, "Langfuse Trace ID：未启用")

	older := q.debug.ToolStarted("read_file", `{"path":"older-fixture"}`)
	newer := q.debug.ToolStarted("wait_for", `{"seconds":37}`)
	newer()
	s = q.takeDebugSnapshot(key, 104)
	assert.Equal(t, "read_file", s.RunningTool)
	assert.Equal(t, "wait_for", s.ToolName)
	assert.Equal(t, `{"seconds":37}`, s.Args.Raw)
	older()
	q.finishDebugTurn()
	s = q.takeDebugSnapshot(key, 105)
	assert.Contains(t, s.sendParams().Text, "回合关联：最近回合")
	assert.Equal(t, "synthetic-turn", s.Turn.LogID)

	isolated := newTopicInbox().takeDebugSnapshot(conversation.Key{ChatID: key.ChatID, ThreadID: 43}, 106)
	assert.Empty(t, isolated.Args.Raw)
	assert.Zero(t, isolated.lastMessage.id)
	assert.Contains(t, isolated.sendParams().Text, "SQLite 回合 ID：未知")

	q.beginDebugTurn(t.Context(), 0, "synthetic-automatic")
	s = q.takeDebugSnapshot(key, 107)
	assert.Contains(t, s.sendParams().Text, "起始消息（当前回合）：无")
	assert.Equal(t, 101, s.lastMessage.id)
	q.clearDebugTool()
	assert.Contains(t, q.takeDebugSnapshot(key, 108).sendParams().Text, "最近函数调用：无")
}

func withDebugTopicAnchor(m *models.Message) {
	m.Chat.IsForum = true
	m.ReplyToMessage = &models.Message{
		ID: m.MessageThreadID, Chat: m.Chat, From: m.From,
		IsTopicMessage: true, MessageThreadID: m.MessageThreadID,
		ForumTopicCreated: &models.ForumTopicCreated{Name: "Synthetic topic"},
	}
}

func TestValidDebugMessageWithTopicAnchor(t *testing.T) {
	const chatID, userID = -100123, 456
	for _, tc := range []struct {
		name string
		edit func(*models.Message)
		want bool
	}{
		{name: "exact anchor", want: true},
		{name: "anchor without thread fields", want: true, edit: func(m *models.Message) {
			m.ReplyToMessage.IsTopicMessage = false
			m.ReplyToMessage.MessageThreadID = 0
		}},
		{name: "quote", edit: func(m *models.Message) { m.Quote = &models.TextQuote{Text: "synthetic quote"} }},
		{name: "external reply", edit: func(m *models.Message) { m.ExternalReply = &models.ExternalReplyInfo{} }},
		{name: "story reply", edit: func(m *models.Message) { m.ReplyToStory = &models.Story{} }},
		{name: "checklist task reply", edit: func(m *models.Message) { m.ReplyToChecklistTaskID = 1 }},
		{name: "poll option reply", edit: func(m *models.Message) { m.ReplyToPollOptionID = "synthetic-option" }},
		{name: "other message in the same topic", edit: func(m *models.Message) {
			m.ReplyToMessage.ID++
			m.ReplyToMessage.ForumTopicCreated = nil
		}},
		{name: "different starter ID", edit: func(m *models.Message) { m.ReplyToMessage.ID++ }},
		{name: "different chat", edit: func(m *models.Message) { m.ReplyToMessage.Chat.ID-- }},
		{name: "contradictory nested thread ID", edit: func(m *models.Message) { m.ReplyToMessage.MessageThreadID++ }},
		{name: "missing topic creation marker", edit: func(m *models.Message) { m.ReplyToMessage.ForumTopicCreated = nil }},
		{name: "private", edit: func(m *models.Message) {
			m.Chat = models.Chat{ID: userID, Type: models.ChatTypePrivate}
			m.ReplyToMessage.Chat = m.Chat
		}},
		{name: "general", edit: func(m *models.Message) {
			m.MessageThreadID = 1
			m.ReplyToMessage.ID = 1
			m.ReplyToMessage.MessageThreadID = 1
		}},
		{name: "non-forum supergroup", edit: func(m *models.Message) {
			m.Chat.IsForum = false
			m.ReplyToMessage.Chat.IsForum = false
		}},
		{name: "missing inbound topic marker", edit: func(m *models.Message) { m.IsTopicMessage = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := commandUpdate(100, 42, chatID, userID, "/debug").Message
			withDebugTopicAnchor(m)
			if tc.edit != nil {
				tc.edit(m)
			}
			assert.Equal(t, tc.want, validDebugMessage(m, userID))
		})
	}
}

func TestDebugPollingWhileWaitingAndFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const group, private, user = int64(-123), int64(456), int64(456)
		const thread = 42
		const args = `{ "seconds": 57 }`
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		core, logs := observer.New(zap.InfoLevel)
		var modelCalls atomic.Int32
		var waitReturned atomic.Bool
		releaseBatch := make(chan struct{})
		releaseFailedReply := make(chan struct{})
		provider := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			if modelCalls.Add(1) != 1 {
				t.Error("diagnostics entered the model")
				return "", context.Canceled
			}
			wait := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", args)
			waitReturned.Store(true)
			assert.Contains(t, wait.Output, "tool call canceled")
			return "", ctx.Err()
		})

		// Inline photos require staging in their own turn. They do not wake the wait.
		batch := make([]models.Update, 0, topicQueue+10)
		for i := range topicQueue {
			u := update(int64(i+2), i+101, thread, group, user, "")
			u.Message.Photo = []models.PhotoSize{{FileID: "synthetic-photo", Width: 1, Height: 1}}
			batch = append(batch, u)
		}
		add := func(chat int64, topic int, text string, edit func(*models.Message)) {
			u := commandUpdate(int64(len(batch)+2), topic, chat, user, text)
			if edit != nil {
				edit(u.Message)
			}
			batch = append(batch, u)
		}
		add(group, thread, "/debug", func(m *models.Message) { m.From.ID++ })
		add(group-1, thread, "/debug", nil)
		add(group, thread, "/debug@other_bot", nil)
		add(group, thread, "/debug", func(m *models.Message) {
			m.ForwardOrigin = &models.MessageOrigin{Type: models.MessageOriginTypeUser, MessageOriginUser: &models.MessageOriginUser{SenderUser: models.User{ID: user}}}
		})
		add(group, thread, "/debug", func(m *models.Message) { m.ReplyToMessage = &models.Message{ID: 100} })
		add(group, thread, "/debug", func(m *models.Message) { m.Quote = &models.TextQuote{Text: "synthetic quote"} })
		firstAccepted := len(batch)
		add(group, thread, "/debug@FlashClaw_Test_Bot ignored-debug-argument", withDebugTopicAnchor)
		add(group, thread, "/debug", withDebugTopicAnchor)
		add(group, thread+1, "/debug", nil)
		add(private, 0, "/debug", func(m *models.Message) { m.Chat.Type = models.ChatTypePrivate })

		var polls, replies atomic.Int32
		replyIDs := make(chan string, len(batch))
		opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
			switch method {
			case "getUpdates":
				switch polls.Add(1) {
				case 1:
					telegramOK(w, []models.Update{update(1, 100, thread, group, user, "synthetic start")})
				case 2:
					select {
					case <-releaseBatch:
						telegramOK(w, batch)
					case <-r.Context().Done():
					}
				default:
					<-r.Context().Done()
				}
			case "setMyCommands", "sendChatAction", "setMessageReaction":
				telegramOK(w, true)
			case "sendRichMessage", "editMessageText":
				telegramOK(w, models.Message{ID: 77})
			case "sendMessage":
				body := r.FormValue("text")
				assert.NotContains(t, body, "ignored-debug-argument")
				if !strings.HasPrefix(body, "时间：") {
					telegramOK(w, models.Message{ID: 78})
					return
				}
				var entities []models.MessageEntity
				assert.NoError(t, json.Unmarshal([]byte(r.FormValue("entities")), &entities))
				assert.Equal(t, []models.MessageEntity{{Type: models.MessageEntityTypePre, Length: utf16Units(body)}}, entities)
				chat, topic := r.FormValue("chat_id"), r.FormValue("message_thread_id")
				switch {
				case chat == "-123" && topic == "42":
					assert.Contains(t, body, "队列待处理：64（另有 worker 暂存 0）")
					assert.Contains(t, body, "最近出队：100 ·")
					assert.Contains(t, body, "起始消息（当前回合）：100")
					assert.Contains(t, body, "当前阶段：执行工具 wait_for")
					assert.Contains(t, body, "SQLite 回合 ID：1")
					assert.Contains(t, body, "\n参数："+args)
				case chat == "-123" && topic == "43", chat == "456" && topic == "":
					assert.Contains(t, body, "最近函数调用：无")
					assert.Contains(t, body, "最近出队：无")
					assert.Contains(t, body, "SQLite 回合 ID：未知")
				default:
					t.Errorf("unexpected debug reply scope %s/%s", chat, topic)
				}
				for line := range strings.SplitSeq(body, "\n") {
					if id, ok := strings.CutPrefix(line, "日志 ID："); ok {
						assert.Len(t, logs.FilterMessage("Telegram debug snapshot").FilterField(zap.String("debug_id", id)).All(), 1)
						replyIDs <- id
					}
				}
				if replies.Add(1) == 1 {
					<-releaseFailedReply
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": args})
				} else {
					telegramOK(w, models.Message{ID: 99})
				}
			default:
				t.Errorf("unexpected fixture method: %s", method)
				w.WriteHeader(http.StatusBadRequest)
			}
		})
		workspace := t.TempDir()
		database, channels := storetest.Open(t, workspace)
		done := make(chan error, 1)
		go func() {
			done <- runScopedFixture(ctx, contextTestToken, []int64{group, private}, user, provider, channels, zap.New(core), workspace, "", append(opts, bot.WithDebug())...)
		}()
		synctest.Wait()
		close(releaseBatch)
		synctest.Wait()
		assert.GreaterOrEqual(t, polls.Load(), int32(3))
		close(releaseFailedReply)
		synctest.Wait()
		assert.Equal(t, int32(4), replies.Load())
		assert.False(t, waitReturned.Load())
		assert.Equal(t, int32(1), modelCalls.Load())
		scope, err := lookupTestTopic(ctx, database, user, conversation.Key{ChatID: group, ThreadID: thread})
		require.NoError(t, err)
		rows, err := database.History(ctx, scope, 0, 1<<63-1, 2)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		for _, key := range []conversation.Key{{ChatID: group, ThreadID: thread + 1}, {ChatID: private}, {ChatID: group - 1, ThreadID: thread}} {
			_, err := lookupTestTopic(ctx, database, user, key)
			assert.ErrorIs(t, err, sqlite.ErrNotFound)
		}
		snapshots := logs.FilterMessage("Telegram debug snapshot")
		assert.Len(t, snapshots.All(), 4)
		for _, u := range batch[firstAccepted:] {
			assert.Len(t, snapshots.FilterField(zap.Int("debug_message_id", u.Message.ID)).All(), 1)
		}
		failures := logs.FilterMessage("Telegram debug reply failed").All()
		if assert.Len(t, failures, 1) {
			id, _ := failures[0].ContextMap()["debug_id"].(string)
			assert.Len(t, logs.FilterMessage("Telegram debug snapshot").FilterField(zap.String("debug_id", id)).All(), 1)
		}
		assert.NotContains(t, fmt.Sprint(logs.All()), args)
		assert.NotContains(t, fmt.Sprint(logs.All()), "ignored-debug-argument")
		close(replyIDs)
		unique := make(map[string]bool)
		for id := range replyIDs {
			unique[id] = true
		}
		assert.Len(t, unique, 4)
		cancel()
		require.NoError(t, <-done)
	})
}

type debugBeginStore struct {
	emptyContextStore
	before, release chan struct{}
}

func (s debugBeginStore) BeginUserTurn(ctx context.Context, _ conversation.Key, _ conversation.UserInput, _ string) (int64, error) {
	close(s.before)
	select {
	case <-s.release:
		return 781, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestDebugSnapshotBeforeTurnRowExists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newTopicInbox()
		key := conversation.Key{ChatID: 456}
		q.beginDebugTurn(t.Context(), 0, "previous-fixture")
		q.debug.ObserveRow(780)
		q.finishDebugTurn()
		ctx := q.beginDebugTurn(t.Context(), 100, "current-fixture")
		store := debugBeginStore{before: make(chan struct{}), release: make(chan struct{})}
		session := conversation.New(modelFunc(func(_ context.Context, _ []conversation.Message) (string, error) {
			s := q.takeDebugSnapshot(key, 102)
			assert.Equal(t, int64(781), s.Turn.RowID)
			assert.Equal(t, debugModel, s.Phase)
			return "synthetic answer", nil
		}), store, key)
		done := make(chan error, 1)
		go func() {
			_, err := session.Reply(ctx, "synthetic input")
			done <- err
		}()
		<-store.before
		s := q.takeDebugSnapshot(key, 101)
		assert.Equal(t, debugStore, s.Phase)
		assert.Equal(t, "current-fixture", s.Turn.LogID)
		assert.Zero(t, s.Turn.RowID)
		assert.Contains(t, s.sendParams().Text, "SQLite 回合 ID：尚未生成")
		close(store.release)
		require.NoError(t, <-done)
	})
}

func TestDebugSnapshotClearsToolOnReset(t *testing.T) {
	key := conversation.Key{ChatID: 456}
	q := newTopicInbox()
	finish := q.debug.ToolStarted("read_file", `{"path":"old-conversation-fixture"}`)
	finish()
	opts := contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
		if method != "sendRichMessage" && method != "sendMessage" {
			t.Errorf("unexpected reset fixture method: %s", method)
		}
		telegramOK(w, models.Message{ID: 99, Chat: models.Chat{ID: key.ChatID}})
	})
	b, err := bot.New(contextTestToken, opts...)
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), topicDebugKey{}, q)
	require.True(t, serveContextCommand(ctx, b, key, conversation.New(nil, openTestTopic(t, key).History, key), commandNew, zap.NewNop()))
	s := q.takeDebugSnapshot(key, 103)
	assert.Empty(t, s.Args.Raw)
	assert.Contains(t, s.sendParams().Text, "最近函数调用：无")
}

func TestDebugSnapshotOmitsOversizedArgsInMemory(t *testing.T) {
	const marker = "oversized-synthetic-marker"
	raw := `{"text":"` + marker + strings.Repeat("😀", conversation.MaxTextUnits) + `"}`
	q := newTopicInbox()
	q.debug.ToolStarted("read_file", `{"path":"previous-fixture"}`)()
	finish := q.debug.ToolStarted("write_file", raw)
	defer finish()

	s := q.takeDebugSnapshot(conversation.Key{ChatID: 456}, 101)
	assert.Equal(t, "write_file", s.RunningTool)
	assert.Equal(t, busyturn.Args{Bytes: len(raw), Omitted: true}, q.debug.Read().Args)
	assert.Equal(t, q.debug.Read().Args, s.Args)
	params := s.sendParams()
	assert.Contains(t, params.Text, "最近函数调用：write_file\n参数：已省略")
	assert.NotContains(t, params.Text, marker)

	core, entries := observer.New(zap.InfoLevel)
	s.log(zap.New(core))
	logged := entries.All()
	require.Len(t, logged, 1)
	assert.Equal(t, int64(len(raw)), logged[0].ContextMap()["tool_args_bytes"])
	assert.NotContains(t, fmt.Sprint(logged), marker)
}

type debugBlockingSummarizer struct {
	modelFunc
	entered, release chan struct{}
}

func (m debugBlockingSummarizer) Summarize(ctx context.Context, _ string) (string, error) {
	close(m.entered)
	select {
	case <-m.release:
		return "synthetic summary", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestDebugSnapshotWhileManualCompactionWaitsForSummary(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := conversation.Key{ChatID: 456}
	store := openTestTopic(t, key).History
	rowID, err := store.BeginTurn(ctx, key, strings.Repeat("synthetic input ", 64))
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(ctx, key, rowID, "synthetic answer"))
	opts := contextTestOptions(t, func(w http.ResponseWriter, _ *http.Request, method string) {
		switch method {
		case "sendMessage", "sendRichMessage", "editMessageText":
			telegramOK(w, models.Message{ID: 99, Chat: models.Chat{ID: key.ChatID}})
		default:
			t.Errorf("unexpected compaction fixture method: %s", method)
		}
	})
	b, err := bot.New(contextTestToken, opts...)
	require.NoError(t, err)

	q := newTopicInbox()
	q.beginDebugTurn(ctx, 100, "previous-fixture")
	q.debug.ObserveRow(rowID)
	q.finishDebugTurn()
	require.True(t, q.enqueue(incoming{messageID: 101, command: commandCompact}))
	require.Equal(t, commandCompact, q.next().command)
	ctx = context.WithValue(ctx, topicDebugKey{}, q)
	model := debugBlockingSummarizer{entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveContextCommand(ctx, b, key, conversation.New(model, store, key), commandCompact, zap.NewNop())
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-model.entered:
	case <-ctx.Done():
		t.Fatal("synthetic summarizer was not reached")
	}

	s := q.takeDebugSnapshot(key, 102)
	assert.True(t, s.Active)
	assert.Equal(t, debugModel, s.Phase)
	assert.Equal(t, 101, s.Turn.StartMessage)
	assert.NotEqual(t, "previous-fixture", s.Turn.LogID)
	assert.Zero(t, s.Turn.RowID)
	assert.Contains(t, s.sendParams().Text, "SQLite 回合 ID：尚未生成")
	close(model.release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("synthetic compaction did not complete")
	}
	assert.Equal(t, debugIdle, q.takeDebugSnapshot(key, 103).Phase)
}
