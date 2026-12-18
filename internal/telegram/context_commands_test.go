package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
)

const contextTestToken = "100:context-test"

const contextTestURL = "https://bot-api.invalid"

// Use the SDK's actual request and update handling with an in-process API.
func contextTestOptions(t *testing.T, handle func(http.ResponseWriter, *http.Request, string)) []bot.Option {
	t.Helper()
	client := &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		method, ok := strings.CutPrefix(r.URL.String(), contextTestURL+"/bot"+contextTestToken+"/")
		if !ok || r.Method != http.MethodPost {
			return nil, fmt.Errorf("unexpected fixture endpoint")
		}
		if r.Header.Get("Content-Type") != "" {
			if err := r.ParseMultipartForm(64 << 10); err != nil {
				return nil, fmt.Errorf("parse %s fixture form: %w", method, err)
			}
			defer r.MultipartForm.RemoveAll()
		}
		rec := httptest.NewRecorder()
		if method == "getMe" {
			telegramOK(rec, models.BotFullInfo{
				ID: contextTestBotID, IsBot: true, Username: "flashclaw_test_bot", ActiveUsernames: []string{"flashclaw_alias_bot"},
			})
		} else {
			handle(rec, r, method)
		}
		return rec.Result(), nil
	})}
	return []bot.Option{bot.WithServerURL(contextTestURL), bot.WithHTTPClient(time.Minute, mediaAPIClient{client})}
}

func commandUpdate(id int64, thread int, chatID, userID int64, text string) models.Update {
	u := update(id, int(id), thread, chatID, userID, text)
	u.Message.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeBotCommand, Length: len(text)}}
	return u
}

func TestTelegramContextCommandRouting(t *testing.T) {
	const chatID, userID = -1002020, 710
	for _, tc := range []struct {
		name, text string
		edit       func(*models.Message)
		command    contextCommand
		routed     bool
		attachment bool
		general    bool
	}{
		{name: "bare compact", text: "/compact", command: commandCompact, routed: true},
		{name: "bare new", text: "/new", command: commandNew, routed: true},
		{name: "bare tickers", text: "/tickers", command: commandTicker, routed: true},
		{name: "bare models", text: "/models", command: commandModel, routed: true},
		{name: "bare providers", text: "/providers", command: commandProviders, routed: true},
		{name: "bare model", text: "/model", command: commandModel, routed: true},
		{name: "model arguments", text: "/model provider/model", command: commandModel, routed: true},
		{name: "primary username", text: "/new@FlashClaw_Test_Bot extra", command: commandNew, routed: true},
		{name: "active username", text: "/compact@flashclaw_alias_bot", command: commandCompact, routed: true},
		{name: "leading mention", text: "@FlashClaw_Alias_Bot /providers", command: commandProviders, routed: true},
		{name: "General ignores a stray thread ID", text: "/new", command: commandNew, routed: true, general: true,
			edit: func(m *models.Message) { m.IsTopicMessage = false }},
		{name: "another bot", text: "/new@another_bot extra"},
		{name: "username prefix", text: "/compact@flashclaw_test_bot_two"},
		{name: "unknown", text: "/start", routed: true},
		{name: "command prefix", text: "/newer", routed: true},
		{name: "absolute path", text: "/tmp/example.png", routed: true},
		{name: "command-shaped path", text: "/models/foo", routed: true},
		{name: "path contains at", text: "/models@flashclaw_test_bot/foo", routed: true},
		{name: "arguments", text: "/compact\nnow", command: commandCompact, routed: true},
		{name: "Unicode whitespace", text: " /new\u3000now", command: commandNew, routed: true},
		{name: "trailing space", text: "/new ", command: commandNew, routed: true},
		{name: "plain pasted text", text: "/new", command: commandNew, routed: true, edit: func(m *models.Message) { m.Entities = nil }},
		{name: "linked command label", text: "/new", routed: true, edit: func(m *models.Message) {
			m.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeTextLink, Length: len(m.Text), URL: "https://example.invalid/help"}}
		}},
		{name: "linked argument", text: "/new help", command: commandNew, routed: true, edit: func(m *models.Message) {
			m.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeTextLink, Offset: len("/new "), Length: len("help"), URL: "https://example.invalid/help"}}
		}},
		{name: "formatted argument", text: "/new test", command: commandNew, routed: true, edit: func(m *models.Message) {
			m.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeCode, Offset: len("/new "), Length: len("test")}}
		}},
		{name: "in prose", text: "try /new", routed: true, edit: func(m *models.Message) {
			m.Entities[0].Offset, m.Entities[0].Length = len("try "), len("/new")
		}},
		{name: "formatted quote", text: "/new", routed: true, edit: func(m *models.Message) {
			m.Entities = append(m.Entities, models.MessageEntity{Type: models.MessageEntityTypeBlockquote, Length: len(m.Text)})
		}},
		{name: "forwarded command", text: "/new", routed: true, edit: func(m *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }},
		{name: "quoted reply", text: "/new", routed: true, edit: func(m *models.Message) {
			m.Quote = &models.TextQuote{Text: m.Text, Entities: m.Entities}
			m.Text, m.Entities = "comment on quote", nil
		}},
		{name: "caption", text: "/compact", routed: true, attachment: true, edit: func(m *models.Message) {
			m.Caption, m.CaptionEntities = m.Text, m.Entities
			m.Text, m.Entities = "", nil
			m.Document = &models.Document{FileID: "fixture-document"}
		}},
		{name: "wrong user", text: "/new", edit: func(m *models.Message) { m.From.ID++ }},
		{name: "wrong chat", text: "/new", edit: func(m *models.Message) { m.Chat.ID-- }},
		{name: "bot sender", text: "/new", edit: func(m *models.Message) { m.From.IsBot = true }},
		{name: "anonymous sender", text: "/new", edit: func(m *models.Message) { m.SenderChat = &models.Chat{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := commandUpdate(1, 42, chatID, userID, tc.text)
			if tc.edit != nil {
				tc.edit(u.Message)
			}
			me := &models.BotFullInfo{Username: "flashclaw_test_bot", ActiveUsernames: []string{"flashclaw_alias_bot"}}
			var got incoming
			var key conversation.Key
			var routed bool
			if command, ignored := telegramCommand(u.Message, me); !ignored {
				key, got, routed = route(u.Message, chatID, userID, contextTestBotID, command, nil)
			}
			if routed != tc.routed || got.command != tc.command || (got.attachment != nil) != tc.attachment {
				t.Fatalf("routed=%v item=%+v", routed, got)
			}
			if got.command != "" {
				require.Empty(t, got.text, "command carried prompt text")
			} else if routed && !tc.attachment && !slices.ContainsFunc(u.Message.Entities, isArtifactReference) {
				require.Equal(t, strings.TrimSpace(u.Message.Text), got.text)
			}
			wantThread := 42
			if tc.general {
				wantThread = 0
			}
			if routed && key != (conversation.Key{ChatID: chatID, ThreadID: wantThread}) {
				t.Fatalf("routed key = %+v", key)
			}
		})
	}
}

func checkContextCommandMenu(t *testing.T, r *http.Request, scopeType string, chatID, userID int64) {
	t.Helper()
	var scope struct {
		Type   string
		ChatID int64 `json:"chat_id"`
		UserID int64 `json:"user_id"`
	}
	if err := json.Unmarshal([]byte(r.FormValue("scope")), &scope); err != nil ||
		scope.Type != scopeType || scope.ChatID != chatID || scope.UserID != userID {
		t.Errorf("command scope = %q, err=%v", r.FormValue("scope"), err)
	}
	var commands []models.BotCommand
	if err := json.Unmarshal([]byte(r.FormValue("commands")), &commands); err != nil || len(commands) != 6 ||
		commands[0].Command != "compact" || commands[1].Command != "new" || commands[2].Command != "tickers" || commands[3].Command != "models" || commands[4].Command != "providers" ||
		commands[0].Description == "" || commands[1].Description == "" || commands[2].Description == "" || commands[3].Description == "" || commands[4].Description == "" ||
		commands[5].Command != "debug" || commands[5].Description != "查看此话题的排障快照" {
		t.Errorf("command menu = %+v, err=%v", commands, err)
	}
	if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > commandMenuTimeout {
		t.Error("menu request lacks the short setup timeout")
	}
}

func TestTelegramPrivateCommandMenuFailureStillPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chatID, userID = 710, 710
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		setupCalls, polls := 0, 0
		opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
			switch method {
			case "setMyCommands":
				setupCalls++
				checkContextCommandMenu(t, r, "chat", chatID, 0)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": false, "error_code": http.StatusForbidden, "description": contextTestURL + "/bot" + contextTestToken,
				})
			case "getUpdates":
				polls++
				cancel()
				telegramOK(w, []models.Update{})
			default:
				t.Errorf("unexpected API call %s", method)
				w.WriteHeader(http.StatusBadRequest)
			}
		})
		core, logs := observer.New(zap.WarnLevel)
		dir := t.TempDir()
		_, channels := storetest.Open(t, dir)
		if err := RunScoped(ctx, contextTestToken, []int64{chatID}, userID, nil, channels, zap.New(core), dir, "", opts...); err != nil {
			t.Fatal(err)
		}
		warnings := logs.FilterMessage("Telegram command menu setup failed").All()
		if setupCalls != 1 || polls != 1 || len(warnings) != 1 || warnings[0].ContextMap()["outcome"] != "api_error" {
			t.Fatalf("menu setup calls=%d polls=%d warnings=%v", setupCalls, polls, warnings)
		}
		logged := fmt.Sprint(logs.All())
		if strings.Contains(logged, contextTestToken) || strings.Contains(logged, contextTestURL) {
			t.Fatal("menu failure logged URL or token")
		}
	})
}

func TestContextCommandAndMediaAreFollowUpBarriers(t *testing.T) {
	queue := newTopicInbox()
	queue.enqueue(incoming{text: "before command"})
	queue.enqueue(incoming{command: commandNew})
	queue.enqueue(incoming{text: "between command and media"})
	queue.enqueue(incoming{attachment: &attachment{kind: "document"}})
	queue.enqueue(incoming{command: commandCompact})
	queue.enqueue(incoming{text: "after media and command"})
	for _, tc := range []struct {
		text    []string
		command contextCommand
		media   bool
	}{
		{text: []string{"before command"}, command: commandNew},
		{text: []string{"between command and media"}, media: true},
		{command: commandCompact},
	} {
		if got := drainFollowUpTexts(queue.drainFollowUps(maxFollowUps, nil)); !slices.Equal(got, tc.text) {
			t.Fatalf("follow-ups=%v, want %v", got, tc.text)
		}
		if got := drainFollowUpTexts(queue.drainFollowUps(maxFollowUps, nil)); len(got) != 0 {
			t.Fatalf("checkpoint passed a pending barrier: %v", got)
		}
		item := queue.next()
		if item.command != tc.command || (item.attachment != nil) != tc.media {
			t.Fatalf("pending item=%+v, want command=%q, media=%v", item, tc.command, tc.media)
		}
	}
	if got := drainFollowUpTexts(queue.drainFollowUps(maxFollowUps, nil)); !slices.Equal(got, []string{"after media and command"}) {
		t.Fatalf("last follow-up = %v", got)
	}
}

type contextTestModel struct {
	modelFunc
	summarize func(context.Context, string) (string, error)
}

func (m contextTestModel) Summarize(ctx context.Context, transcript string) (string, error) {
	return m.summarize(ctx, transcript)
}

type contextTestOutput struct {
	method string
	form   url.Values
}

func contextTestReply(t *testing.T, w http.ResponseWriter, r *http.Request, method string, outputs chan<- contextTestOutput) {
	t.Helper()
	contextTestReplyWithID(t, w, r, method, outputs, 801)
}

func contextTestReplyWithID(t *testing.T, w http.ResponseWriter, r *http.Request, method string, outputs chan<- contextTestOutput, sendID int) {
	t.Helper()
	switch method {
	case "setMessageReaction", "sendChatAction":
		telegramOK(w, true)
	case "sendMessage", "editMessageText", "sendRichMessage":
		id := sendID
		if method == "editMessageText" {
			var err error
			id, err = strconv.Atoi(r.FormValue("message_id"))
			if err != nil || id <= 0 {
				t.Errorf("invalid edit target %q", r.FormValue("message_id"))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		outputs <- contextTestOutput{method, r.MultipartForm.Value}
		telegramOK(w, models.Message{ID: id})
	default:
		t.Errorf("unexpected Bot API method %s", method)
		w.WriteHeader(http.StatusBadRequest)
	}
}
