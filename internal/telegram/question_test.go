package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

const (
	questionTestChat             = -1002020
	questionTestUser             = 710
	questionTestTopic            = 42
	questionTestLabel            = "🌧️ A *literal*"
	questionTestRecommendedLabel = questionTestLabel + " (推荐)"
	questionTestOther            = "B，按原计划"
)

type questionTestEvent struct {
	method string
	models.Message
	rich string
}

type questionBotTest struct {
	key      conversation.Key
	t        *testing.T
	ctx      context.Context
	updates  chan []models.Update
	requests chan []conversation.Message
	output   chan questionTestEvent
	acks     chan string
	stop     func()
	updateID int64
}

var questionTestKey = conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}

func startQuestionBotTest(t *testing.T, channels *sqlite.Channels) *questionBotTest {
	return startQuestionBotTestWithModel(t, channels, nil)
}

func startQuestionBotTestWithModel(t *testing.T, channels *sqlite.Channels, override conversation.Model) *questionBotTest {
	t.Helper()
	return startQuestionBotTestForKey(t, channels, override, questionTestKey)
}

func startQuestionBotTestForKey(t *testing.T, channels *sqlite.Channels, override conversation.Model, key conversation.Key) *questionBotTest {
	t.Helper()
	workspace := t.TempDir()
	return startQuestionFixture(t, key, override, func(ctx context.Context, backend conversation.Model, opts []bot.Option, _ <-chan []models.Update) error {
		return runScopedFixture(ctx, contextTestToken, []int64{key.ChatID}, questionTestUser, backend, channels, zap.NewNop(), workspace, "", opts...)
	})
}

func startQuestionFixture(t *testing.T, key conversation.Key, override conversation.Model, start func(context.Context, conversation.Model, []bot.Option, <-chan []models.Update) error) *questionBotTest {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	f := &questionBotTest{
		t: t, key: key, ctx: ctx, updates: make(chan []models.Update, 1), requests: make(chan []conversation.Message, 20),
		output: make(chan questionTestEvent, 20), acks: make(chan string, 32),
	}
	var sentID atomic.Int32
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		switch method {
		case "getUpdates":
			var updates []string
			if err := json.Unmarshal([]byte(r.FormValue("allowed_updates")), &updates); err != nil || !slices.Equal(updates, []string{"message", "callback_query"}) {
				t.Errorf("allowed_updates=%v, err=%v", updates, err)
			}
			select {
			case batch := <-f.updates:
				telegramOK(w, batch)
			case <-r.Context().Done():
				telegramOK(w, []models.Update{})
			}
		case "answerCallbackQuery":
			f.acks <- r.FormValue("callback_query_id")
			telegramOK(w, true)
		case "sendMessage", "sendRichMessage", "editMessageReplyMarkup", "editMessageText":
			chat, _ := strconv.ParseInt(r.FormValue("chat_id"), 10, 64)
			thread, _ := strconv.Atoi(r.FormValue("message_thread_id"))
			if chat != key.ChatID || r.FormValue("parse_mode") != "" {
				t.Errorf("unexpected chat or parse_mode for %s", method)
			}
			m := models.Message{
				Date: 123, Chat: models.Chat{ID: chat}, From: &models.User{ID: 100, IsBot: true}, Text: r.FormValue("text"),
			}
			if method == "editMessageReplyMarkup" || method == "editMessageText" {
				m.ID, _ = strconv.Atoi(r.FormValue("message_id"))
				thread = key.ThreadID
			} else {
				m.ID = 1000 + int(sentID.Add(1))
			}
			m.MessageThreadID, m.IsTopicMessage = thread, thread > 1
			if raw := r.FormValue("reply_markup"); raw != "" {
				assert.NoError(t, json.Unmarshal([]byte(raw), &m.ReplyMarkup), "bad keyboard")
			}
			if raw := r.FormValue("entities"); raw != "" {
				assert.NoError(t, json.Unmarshal([]byte(raw), &m.Entities), "bad entities")
			}
			if m.Text == "查看 AI Studio 用量和月度支出上限" {
				assert.JSONEq(t, `{"is_disabled":true}`, r.FormValue("link_preview_options"))
			}
			if method == "sendRichMessage" {
				m.Text = testRichMarkdown(t, r.FormValue("rich_message"))
			}
			rich := r.FormValue("rich_message")
			if method == "editMessageText" {
				assert.Empty(t, m.Text)
				assert.Empty(t, m.Entities)
				assert.NoError(t, json.Unmarshal([]byte(rich), &m.RichMessage))
			}
			f.output <- questionTestEvent{method, m, rich}
			if method == "editMessageText" && strings.Contains(rich, "Rejected edit") {
				w.WriteHeader(http.StatusBadRequest)
				if _, err := fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: synthetic edit rejection"}`); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
			} else if m.Text == "Unconfirmed question" {
				telegramOK(w, models.Message{})
			} else {
				telegramOK(w, m)
			}
		case "setMyCommands", "sendChatAction", "setMessageReaction":
			telegramOK(w, true)
		default:
			t.Errorf("unexpected Bot API method %q", method)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	model := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
		_, finish, err := conversation.DispatchModelRequest(conversation.InputTransport(ctx))
		if err != nil {
			return "", err
		}
		defer finish()
		f.requests <- messages
		input := messages[len(messages)-1].Content
		if args, ok := strings.CutPrefix(input, "ask:"); ok {
			mode, text, _ := strings.Cut(args, ":")
			set := tools.ForTurn(ctx, nil)
			defs := set.Definitions()
			names := make([]string, 0, len(defs))
			for _, def := range defs {
				names = append(names, def.Name)
			}
			assert.Equal(t, telegramToolCatalogNames, names)
			payload, err := json.Marshal(tools.TelegramQuestion{Text: text, Options: []tools.QuestionOption{{Text: questionTestLabel, Recommended: true}, {Text: questionTestOther}}, Mode: tools.QuestionMode(mode)})
			if err != nil {
				return "", err
			}
			result := set.Execute(ctx, "ask_question", string(payload))
			if result.Terminal == nil {
				return "", fmt.Errorf("test question did not stage: %s", result.Output)
			}
			return result.Terminal.Text, nil
		}
		return "reply: " + input, nil
	})
	var backend conversation.Model = model
	if override != nil {
		backend = override
	}
	done := make(chan error, 1)
	go func() {
		done <- start(ctx, backend, opts, f.updates)
	}()
	f.stop = sync.OnceFunc(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	return f
}

func (f *questionBotTest) push(updates ...models.Update) {
	f.t.Helper()
	select {
	case f.updates <- updates:
	case <-f.ctx.Done():
		f.t.Fatal("timed out feeding updates")
	}
	synctest.Wait()
}

func (f *questionBotTest) msg(input string, reply *models.Message) models.Update {
	f.updateID++
	u := update(f.updateID, int(f.updateID), questionTestTopic, questionTestChat, questionTestUser, input)
	u.Message.ReplyToMessage = reply
	return u
}

func (f *questionBotTest) click(m models.Message, row int) models.Update {
	f.updateID++
	return models.Update{ID: f.updateID, CallbackQuery: &models.CallbackQuery{
		ID: fmt.Sprint(f.updateID), From: models.User{ID: questionTestUser}, Data: m.ReplyMarkup.InlineKeyboard[row][0].CallbackData,
		Message: models.MaybeInaccessibleMessage{Message: &m},
	}}
}

func (f *questionBotTest) ack(updates ...models.Update) {
	f.t.Helper()
	want := make(map[string]int)
	for _, u := range updates {
		want[u.CallbackQuery.ID]++
	}
	for range updates {
		select {
		case id := <-f.acks:
			if want[id] <= 0 {
				f.t.Fatalf("unexpected callback acknowledgment %q", id)
			}
			want[id]--
		case <-f.ctx.Done():
			f.t.Fatal("callback was not promptly acknowledged")
		}
	}
}

func (f *questionBotTest) expect(method string) models.Message {
	f.t.Helper()
	return f.expectEvent(method).Message
}

func (f *questionBotTest) expectEvent(method string) questionTestEvent {
	f.t.Helper()
	select {
	case got := <-f.output:
		if got.method != method || got.MessageThreadID != f.key.ThreadID {
			f.t.Fatalf("expected %s in the question topic, got %+v", method, got)
		}
		return got
	case <-f.ctx.Done():
		f.t.Fatalf("timed out waiting for %s", method)
		return questionTestEvent{}
	}
}

func (f *questionBotTest) request(input string) []conversation.Message {
	f.t.Helper()
	got := f.nextRequest()
	if last := got[len(got)-1]; !reflect.DeepEqual(last, conversation.Message{Role: "user", Content: input}) {
		f.t.Fatalf("unexpected user message %+v, want %q", last, input)
	}
	return got
}

func (f *questionBotTest) replyRequest(input, quote string) []conversation.Message {
	f.t.Helper()
	got := f.nextRequest()
	last := got[len(got)-1]
	if !reflect.DeepEqual(last, conversation.Message{Role: "user", Content: last.Content}) {
		f.t.Fatalf("unexpected reply message %+v", last)
	}
	checkTextReply(f.t, last.Content, input, &quote)
	return got
}

func (f *questionBotTest) nextRequest() []conversation.Message {
	f.t.Helper()
	select {
	case got := <-f.requests:
		return got
	case <-f.ctx.Done():
		f.t.Fatal("timed out waiting for a model request")
		return nil
	}
}

func (f *questionBotTest) ask(mode, text string) models.Message {
	f.t.Helper()
	input := "ask:" + mode + ":" + text
	f.push(f.msg(input, nil))
	return f.expectQuestion(mode, text)
}

func (f *questionBotTest) expectQuestion(mode, text string) models.Message {
	f.t.Helper()
	f.request("ask:" + mode + ":" + text)
	m := f.expect("sendMessage")
	if m.Text != text || len(m.Entities) != 0 || !isQuestionMessage(&m) || m.ReplyMarkup == nil {
		f.t.Fatalf("unexpected question message: %+v", m)
	}
	rows := m.ReplyMarkup.InlineKeyboard
	wantRows := 2
	if mode == "multi" {
		wantRows++
	}
	if len(rows) != wantRows || len(rows[0]) != 1 || len(rows[1]) != 1 || rows[0][0].Text != questionTestRecommendedLabel || rows[1][0].Text != questionTestOther {
		f.t.Fatalf("unexpected keyboard: %+v", m.ReplyMarkup)
	}
	for _, row := range rows {
		if data := row[0].CallbackData; data == "" || len(data) > 64 || strings.Contains(data, row[0].Text) {
			f.t.Fatalf("unsafe callback payload: %q", data)
		}
	}
	return m
}

func questionTestHistory(m models.Message) string {
	return m.Text + "\n\n1. " + questionTestLabel + "\n2. " + questionTestOther
}

func (f *questionBotTest) closed(m models.Message, first, second bool) models.Message {
	f.t.Helper()
	cleared := f.expectEvent("editMessageText")
	if cleared.ID != m.ID || cleared.ReplyMarkup == nil || len(cleared.ReplyMarkup.InlineKeyboard) != 0 {
		f.t.Fatalf("keyboard was not cleared on the original message: %+v", cleared)
	}
	firstPrefix, secondPrefix := "1️⃣ ", "2️⃣ "
	if first {
		firstPrefix = "✅ "
	}
	if second {
		secondPrefix = "✅ "
	}
	checkQuestionRichResult(f.t, cleared.rich, m.Text,
		closedTestOption{firstPrefix, questionTestRecommendedLabel, first},
		closedTestOption{secondPrefix, questionTestOther, second},
	)
	return cleared.Message
}

func (f *questionBotTest) answered(m models.Message, input string, first, second bool) models.Message {
	f.t.Helper()
	closed := f.closed(m, first, second)
	request := f.request(input)
	if len(request) < 3 || !reflect.DeepEqual(request[len(request)-2], conversation.Message{Role: "assistant", Content: questionTestHistory(m)}) {
		f.t.Fatalf("the fresh answer turn lost the canonical question: %+v", request)
	}
	if got := f.expect("sendRichMessage"); got.Text != "reply: "+input {
		f.t.Fatalf("unexpected final reply: %q", got.Text)
	}
	return closed
}

func (f *questionBotTest) quiet() {
	f.t.Helper()
	synctest.Wait()
	if len(f.requests) != 0 || len(f.output) != 0 || len(f.acks) != 0 {
		f.t.Fatalf("unexpected pending requests=%d messages=%d acknowledgments=%d", len(f.requests), len(f.output), len(f.acks))
	}
}

func TestPollingAskQuestion(t *testing.T) {
	key := conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}
	t.Run("single with prompt acknowledgment and text race", func(t *testing.T) {
		_, channels := storetest.Open(t, t.TempDir())
		synctest.Test(t, func(t *testing.T) {
			f := startQuestionBotTest(t, channels)
			defer f.stop()
			q := f.ask("single", "🌧️ **选哪项？**")
			store := bindTestTopic(t, channels, questionTestUser, key).History
			_, rows := loadContextTestTurns(t, store, key)
			checkContextTestArchive(t, rows, []conversation.Turn{{User: "ask:single:🌧️ **选哪项？**", Assistant: questionTestHistory(q)}})
			f.quiet()

			wrongUser, wrongChat, wrongTopic := f.click(q, 0), f.click(q, 0), f.click(q, 0)
			wrongUser.CallbackQuery.From.ID++
			wrongChat.CallbackQuery.Message.Message.Chat.ID--
			wrongTopic.CallbackQuery.Message.Message.MessageThreadID++
			missing, inaccessible, forged, otherMessage := f.click(q, 0), f.click(q, 0), f.click(q, 0), f.click(q, 0)
			missing.CallbackQuery.Message.Message = nil
			inaccessible.CallbackQuery.Message = models.MaybeInaccessibleMessage{
				Type: models.MaybeInaccessibleMessageTypeInaccessibleMessage, InaccessibleMessage: &models.InaccessibleMessage{Chat: q.Chat, MessageID: q.ID},
			}
			forged.CallbackQuery.Data = "fcq:forged:1"
			otherMessage.CallbackQuery.Message.Message.ID++
			badAction := f.click(q, 0)
			badAction.CallbackQuery.Data += "99"
			click := f.click(q, 1)
			duplicate := click
			f.updateID++
			duplicate.ID = f.updateID
			clicks := []models.Update{wrongUser, wrongChat, wrongTopic, missing, inaccessible, forged, otherMessage, badAction, click, duplicate}
			f.push(append(clicks, f.msg("racing text reply", &q))...)
			f.ack(clicks...)
			const answer = "通过 Telegram 按钮选择了第 2 项。"
			f.answered(q, answer, false, true)
			late := f.click(q, 0)
			f.push(late)
			f.ack(late)
			f.quiet()
			_, rows = loadContextTestTurns(t, store, key)
			checkContextTestArchive(t, rows, []conversation.Turn{
				{User: "ask:single:🌧️ **选哪项？**", Assistant: questionTestHistory(q)}, {User: answer, Assistant: "reply: " + answer},
			})
		})
	})
	t.Run("multi toggle and submit", func(t *testing.T) {
		_, channels := storetest.Open(t, t.TempDir())
		synctest.Test(t, func(t *testing.T) {
			f := startQuestionBotTest(t, channels)
			defer f.stop()
			q := f.ask("multi", "Which topics?")
			store := bindTestTopic(t, channels, questionTestUser, key).History
			empty := f.click(q, 2)
			f.push(empty)
			f.ack(empty)
			f.quiet()
			first := f.click(q, 0)
			f.push(first, first)
			f.ack(first, first)
			one := f.expect("editMessageReplyMarkup")
			if rows := one.ReplyMarkup.InlineKeyboard; one.ID != q.ID || rows[0][0].Text != "✓ "+questionTestRecommendedLabel || rows[1][0].Text != questionTestOther {
				t.Fatalf("first toggle did not update the correct keyboard: %+v", one)
			}
			f.quiet()
			second := f.click(one, 1)
			f.push(second)
			f.ack(second)
			two := f.expect("editMessageReplyMarkup")
			if rows := two.ReplyMarkup.InlineKeyboard; two.ID != q.ID || rows[0][0].Text != "✓ "+questionTestRecommendedLabel || rows[1][0].Text != "✓ "+questionTestOther {
				t.Fatalf("second toggle did not retain both choices: %+v", two)
			}
			stale := f.click(one, 2)
			f.push(stale)
			f.ack(stale)
			f.quiet()
			submit := f.click(two, 2)
			f.push(submit)
			f.ack(submit)
			const answer = "通过 Telegram 按钮选择了第 1、2 项。"
			f.answered(q, answer, true, true)
			f.quiet()
			_, rows := loadContextTestTurns(t, store, key)
			checkContextTestArchive(t, rows, []conversation.Turn{{User: "ask:multi:Which topics?", Assistant: questionTestHistory(q)}, {User: answer, Assistant: "reply: " + answer}})
		})
	})
	t.Run("direct reply, replacement and reset", func(t *testing.T) {
		_, channels := storetest.Open(t, t.TempDir())
		synctest.Test(t, func(t *testing.T) {
			f := startQuestionBotTest(t, channels)
			defer f.stop()
			old := f.ask("single", "First question")
			f.push(f.msg("ask:multi:Replacement question", nil))
			closed := f.closed(old, false, false)
			q := f.expectQuestion("multi", "Replacement question")
			stale := f.click(old, 0)
			wrongTopic, wrongUser := f.msg("wrong topic", nil), f.msg("wrong user", &q)
			wrongTopic.Message.MessageThreadID++
			wrongTopic.Message.ExternalReply = &models.ExternalReplyInfo{
				Chat: &q.Chat, MessageID: q.ID,
				Origin: models.MessageOrigin{Type: models.MessageOriginTypeUser, MessageOriginUser: &models.MessageOriginUser{SenderUser: *q.From}},
			}
			wrongUser.Message.From.ID++
			f.push(stale, f.msg("stale text", &closed), wrongTopic, wrongUser)
			f.ack(stale)
			if got := f.expect("sendMessage"); got.Text != fmt.Sprintf("未授权。你的用户 ID：%d；群 ID：%d。", questionTestUser+1, questionTestChat) {
				t.Fatalf("unexpected discovery notice: %q", got.Text)
			}
			f.quiet()
			toggle := f.click(q, 0)
			f.push(toggle)
			f.ack(toggle)
			f.expect("editMessageReplyMarkup")
			reply := f.msg("我选第 2 项", &q)
			reply.Message.Quote = &models.TextQuote{Text: q.Text}
			f.push(reply)
			f.answered(q, "我选第 2 项", false, false)

			path := f.ask("single", "Which path?")
			answer := f.msg("/a/path", &path)
			answer.Message.Quote = &models.TextQuote{Text: "Selected part of the question"}
			f.push(answer)
			f.answered(path, "/a/path", false, false)

			reset := f.ask("single", "Reset question")
			f.updateID++
			f.push(commandUpdate(f.updateID, questionTestTopic, questionTestChat, questionTestUser, "/new"))
			if got := f.expect("sendMessage"); got.Text != "本会话已重置。" {
				t.Fatalf("unexpected reset notice %q", got.Text)
			}
			closed = f.closed(reset, false, false)
			late := f.click(reset, 0)
			f.push(late, f.msg("late direct reply", &closed))
			f.ack(late)
			f.quiet()
			ordinary := models.Message{ID: 888, Chat: q.Chat, From: q.From, Text: "ordinary bot message", MessageThreadID: questionTestTopic, IsTopicMessage: true}
			f.push(f.msg("new user input", &ordinary))
			if got := f.replyRequest("new user input", ordinary.Text); len(got) != 1 {
				t.Fatalf("reset retained prior messages: %+v", got)
			}
			f.expect("sendRichMessage")
			f.quiet()
		})
	})
	t.Run("unconfirmed delivery and restart", func(t *testing.T) {
		_, channels := storetest.Open(t, t.TempDir())
		synctest.Test(t, func(t *testing.T) {
			f := startQuestionBotTest(t, channels)
			defer f.stop()
			q := f.ask("single", "Question before restart")
			f.push(f.msg("ask:single:Unconfirmed question", nil))
			closed := f.closed(q, false, false)
			failed := f.expectQuestion("single", "Unconfirmed question")
			press := f.click(failed, 0)
			f.push(press, f.msg("answer to unconfirmed question", &failed))
			f.ack(press)
			f.quiet()
			press = f.click(q, 0)
			f.push(press)
			f.ack(press)
			f.quiet()
			open := f.ask("single", "Open at restart")
			f.stop()

			restarted := startQuestionBotTest(t, channels)
			defer restarted.stop()
			restarted.updateID = f.updateID // Telegram native IDs do not restart with the bot.
			press = restarted.click(open, 1)
			legacy := q
			legacy.ReplyMarkup = nil
			legacy.Text = questionTestHistory(q) + "\n\n" + questionReplyHint
			legacy.Entities = []models.MessageEntity{questionHintEntity(legacy.Text)}
			restarted.push(press, restarted.msg("stale open reply after restart", &open), restarted.msg("stale legacy reply after restart", &legacy))
			restarted.ack(press)
			restarted.quiet()
			// The closed message is an ordinary reply target after restart.
			require.Empty(t, closed.Text)
			require.NotNil(t, closed.RichMessage)
			restarted.push(restarted.msg("ordinary after restart", &closed))
			wantReference := q.Text + "\n1️⃣ " + questionTestRecommendedLabel + "\n2️⃣ " + questionTestOther
			request := restarted.replyRequest("ordinary after restart", wantReference)
			if len(request) != 7 || request[1].Content != questionTestHistory(q) || request[3].Content != questionTestHistory(failed) || request[5].Content != questionTestHistory(open) {
				t.Fatalf("restart lost saved questions or injected an answer: %+v", request)
			}
			restarted.expect("sendRichMessage")
			restarted.quiet()
		})
	})
}

func TestPollingOrdinaryTextClosesQuestion(t *testing.T) {
	for _, input := range []string{"1", "What time is it?"} {
		t.Run(input, func(t *testing.T) {
			_, channels := storetest.Open(t, t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				f := startQuestionBotTest(t, channels)
				defer f.stop()
				q := f.ask("multi", "Which topics?")
				toggle := f.click(q, 0)
				f.push(toggle)
				f.ack(toggle)
				toggled := f.expect("editMessageReplyMarkup")
				require.NotNil(t, toggled.ReplyMarkup)
				rows := toggled.ReplyMarkup.InlineKeyboard
				require.Len(t, rows, 3)
				require.Len(t, rows[0], 1)
				require.Len(t, rows[2], 1)
				require.Equal(t, "✓ "+questionTestRecommendedLabel, rows[0][0].Text)

				other := f.msg("Input in another topic", nil)
				other.Message.MessageThreadID++
				f.push(other)
				f.request(other.Message.Text)
				select {
				case got := <-f.output:
					require.Equal(t, "sendRichMessage", got.method)
					require.Equal(t, other.Message.MessageThreadID, got.MessageThreadID)
				case <-f.ctx.Done():
					t.Fatal("timed out waiting for reply in the other topic")
				}
				f.quiet()

				submit := f.click(toggled, 2)
				f.push(f.msg(input, nil), submit)
				f.ack(submit)
				f.closed(q, false, false)
				require.Equal(t, []conversation.Message{
					{Role: "user", Content: "ask:multi:Which topics?"},
					{Role: "assistant", Content: questionTestHistory(q)},
					{Role: "user", Content: input},
				}, withoutEmptyImageIDs(f.request(input)))
				require.Equal(t, "reply: "+input, f.expect("sendRichMessage").Text)
				f.quiet()
			})
		})
	}
}

func questionClosureTestSpec() tools.TelegramQuestion {
	return tools.TelegramQuestion{
		Text: "Which topics?", Mode: tools.QuestionMulti,
		Options: []tools.QuestionOption{{Text: questionTestLabel, Recommended: true}, {Text: questionTestOther}},
	}
}

func checkQuestionClosureEdit(t *testing.T, r *http.Request, q *pendingQuestion) {
	t.Helper()
	if !assert.NotNil(t, q, "unexpected question edit") {
		return
	}
	assert.Equal(t, strconv.Itoa(q.messageID), r.FormValue("message_id"))
	assert.Equal(t, strconv.FormatInt(q.key.ChatID, 10), r.FormValue("chat_id"))
	assert.Empty(t, r.FormValue("text"))
	assert.Empty(t, r.FormValue("entities"))
	checkQuestionRichResult(t, r.FormValue("rich_message"), q.spec.Text,
		closedTestOption{"1️⃣ ", questionTestRecommendedLabel, false},
		closedTestOption{"2️⃣ ", questionTestOther, false},
	)
	assert.JSONEq(t, `{"inline_keyboard":[]}`, r.FormValue("reply_markup"))
}

func TestLiveFollowUpClosesQuestionAfterSave(t *testing.T) {
	for _, tc := range []struct {
		name             string
		timer, saveFails bool
	}{
		{name: "chat/saved"},
		{name: "chat/save fails", saveFails: true},
		{name: "timer/saved", timer: true},
		{name: "timer/save fails", timer: true, saveFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}
			active := newPendingQuestion(key, questionClosureTestSpec())
			active.messageID = 49
			active.selected = 1
			queue := newTopicInbox()
			require.True(t, queue.enqueue(incoming{messageID: 51, text: "2"}))
			questionReply := incoming{messageID: 52, text: "reply to the prior question",
				replyTo: questionTarget{key: key, messageID: active.messageID}}
			require.True(t, queue.enqueue(questionReply))
			click := questionCallback{messageID: active.messageID, id: active.id, action: active.submitAction()}
			require.True(t, queue.enqueue(incoming{callback: &click}))
			lane := openTestLane(t, key)
			db := lane.History
			var store conversation.ContextStore = db
			ctx := t.Context()
			item := incoming{text: "Already running"}
			if tc.timer {
				ctx = withTopicTickers(ctx, db, key, time.Now)
				item = incoming{ticker: lane.seedTimerTurn(t, "fixture", "synthetic timer", tickerTestStart)}
			}
			saveFails := tc.saveFails
			if saveFails {
				store = followUpWriteErrorStore{store}
			}
			edits := 0
			opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				switch method {
				case "editMessageText":
					if r.FormValue("message_id") == strconv.Itoa(active.messageID) {
						edits++
						checkQuestionClosureEdit(t, r, active)
					}
					telegramOK(w, models.Message{ID: active.messageID, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: true, MessageThreadID: key.ThreadID})
				case "sendMessage", "sendRichMessage":
					telegramOK(w, models.Message{ID: 52, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: true, MessageThreadID: key.ThreadID})
				case "setMessageReaction", "sendChatAction":
					telegramOK(w, true)
				default:
					t.Errorf("unexpected Bot API method %q", method)
				}
			})
			b, err := bot.New(contextTestToken, opts...)
			require.NoError(t, err)
			model := testTimerModel{func(ctx context.Context, _ []conversation.Message) (string, error) {
				assert.Zero(t, edits)
				inputs, err := conversationtest.TakeFollowUpTexts(ctx)
				if saveFails {
					assert.ErrorIs(t, err, conversation.ErrHistory)
					assert.Empty(t, inputs)
					assert.Zero(t, edits)
					return "", err
				}
				assert.NoError(t, err)
				assert.Equal(t, []string{"2"}, inputs)
				assert.Equal(t, 1, edits)
				next, err := conversationtest.TakeFollowUpTexts(ctx)
				assert.NoError(t, err)
				assert.Empty(t, next, "reply to the closed question must stay in queue order")
				return "Synthetic reply", nil
			}}
			// Start inside a synthetic live turn with a question already pending.
			_, remaining := serveTurn(ctx, b, key, conversation.New(model, store, key), queue, item, zap.NewNop(), nil, active)
			if saveFails {
				assert.Same(t, active, remaining)
				assert.Zero(t, edits)
			} else {
				assert.Nil(t, remaining)
				assert.Equal(t, 1, edits)
			}
			assert.Equal(t, questionReply, queue.next())
			assert.Same(t, &click, queue.next().callback, "button must stay in queue order")
		})
	}
}

type questionResetFailStore struct {
	*sqlite.TextHistory
}

func (s questionResetFailStore) ResetContext(context.Context, conversation.Key) error {
	return errors.New("synthetic reset failure")
}

func TestPollingAskQuestionFailedResetAndEdit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := questionTestKey
		lane := openTestTopic(t, key)
		store := questionResetFailStore{lane.History}
		workspace := t.TempDir()
		f := startQuestionFixture(t, key, nil, func(ctx context.Context, backend conversation.Model, opts []bot.Option, batches <-chan []models.Update) error {
			b, err := bot.New(contextTestToken, opts...)
			if err != nil {
				return err
			}
			queue, issued := newTopicInbox(), new(questionMessages)
			var jobs sqlite.ChannelJobs
			jobs.Bind(lane)
			logger := zap.NewNop()
			media := newMediaTransport(workspace, nil)
			media.images = lane.Images
			shells := tools.NewScopedBackgroundShells(ctx, &jobs, []int64{key.ChatID}, false, workspace, logger, nil)
			defer shells.Close()
			ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)
			ctx = withTopicTickers(ctx, lane.History, key, time.Now)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				serveSession(ctx, b, key, queue, backend, store, conversation.New(backend, store, key), logger, media, issued)
			}()
			defer func() { <-stopped }()
			for {
				select {
				case <-ctx.Done():
					return nil
				case batch := <-batches:
					for _, update := range batch {
						if callback := update.CallbackQuery; callback != nil {
							answerQuestionCallback(ctx, b, callback.ID, zap.NewNop())
							if _, click, ok := routeQuestionCallback(callback, key.ChatID, questionTestUser); ok {
								queue.enqueue(incoming{callback: &click})
							}
							continue
						}
						var command contextCommand
						if update.Message.Text == "/new" {
							command = commandNew
						}
						if _, item, ok := route(update.Message, key.ChatID, questionTestUser, b.ID(), command, issued); ok {
							queue.enqueue(item)
						}
					}
				}
			}
		})
		defer f.stop()
		q := f.ask("single", "Rejected edit")
		f.updateID++
		f.push(commandUpdate(f.updateID, questionTestTopic, questionTestChat, questionTestUser, "/new"))
		if got := f.expect("sendMessage"); got.Text == "本会话已重置。" {
			t.Fatalf("failed reset reported success: %q", got.Text)
		}
		f.quiet()
		click := f.click(q, 0)
		f.push(click)
		f.ack(click)
		f.answered(q, "通过 Telegram 按钮选择了第 1 项。", true, false)

		late := f.click(q, 1)
		f.push(late, f.msg("duplicate text", &q))
		f.ack(late)
		f.quiet()
	})
}

func TestQuestionReplyCacheScopesMessageIDsByChat(t *testing.T) {
	const (
		questionChat = -1002020
		ordinaryChat = -1004040
		botID        = 100
		messageID    = 42
	)
	issued := new(questionMessages)
	issued.remember(questionMessageKey{chatID: questionChat, messageID: messageID})
	botUser := models.User{ID: botID, IsBot: true}
	for _, tc := range []struct {
		name     string
		chatID   int64
		external bool
		want     bool
	}{
		{name: "known question in its chat", chatID: questionChat, want: true},
		{name: "known question in another topic", chatID: questionChat, external: true, want: true},
		{name: "ordinary reply in different chat", chatID: ordinaryChat},
		{name: "ordinary external reply in different chat", chatID: ordinaryChat, external: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := models.Chat{ID: tc.chatID, Type: models.ChatTypeSupergroup}
			const text = "User reply"
			m := &models.Message{
				ID: 1001, Chat: chat, From: &models.User{ID: questionTestUser}, Text: text,
				IsTopicMessage: true, MessageThreadID: questionTestTopic,
			}
			if tc.external {
				m.ExternalReply = &models.ExternalReplyInfo{
					Chat: &chat, MessageID: messageID,
					Origin: models.MessageOrigin{Type: models.MessageOriginTypeUser, MessageOriginUser: &models.MessageOriginUser{SenderUser: botUser}},
				}
			} else {
				m.ReplyToMessage = &models.Message{
					Chat: chat, ID: messageID, From: &botUser, Text: "Unmarked bot message",
					IsTopicMessage: true, MessageThreadID: questionTestTopic,
				}
			}
			key, item, ok := route(m, tc.chatID, questionTestUser, botID, "", issued)
			if !ok || key.ChatID != tc.chatID || key.ThreadID != questionTestTopic || item.text != text {
				t.Fatalf("unexpected route: ok=%t key=%+v item=%+v", ok, key, item)
			}
			if got := item.isQuestionInteraction(nil); got != tc.want {
				t.Fatalf("question interaction = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestQuestionResultKeepsOriginalOptionIndexes(t *testing.T) {
	q := newPendingQuestion(conversation.Key{}, tools.TelegramQuestion{
		Text: "Choose",
		Options: []tools.QuestionOption{
			{Text: "A"}, {Text: "B"}, {Text: "C"}, {Text: "D"},
			{Text: "E"}, {Text: "F"}, {Text: "G"}, {Text: "H", Recommended: true},
		},
		Mode: tools.QuestionMulti,
	})

	assert.Equal(t, "Choose\n1️⃣ A\n2️⃣ B\n3️⃣ C\n4️⃣ D\n5️⃣ E\n6️⃣ F\n7️⃣ G\n8️⃣ H (推荐)", q.spec.ClosedText(0))
	assert.Equal(t, "Choose\n1️⃣ A\n✅ B\n3️⃣ C\n4️⃣ D\n5️⃣ E\n6️⃣ F\n7️⃣ G\n✅ H (推荐)", q.spec.ClosedText(1<<1|1<<7))
}
