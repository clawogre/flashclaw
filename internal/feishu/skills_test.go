package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

type skillTransport func(*http.Request) (*http.Response, error)

func (f skillTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFeishuPrivateSkillTurn(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	skill := filepath.Join(dir, "skills", "fixture")
	require.NoError(t, os.MkdirAll(skill, 0700))
	const (
		description  = "Reverse a two-word phrase"
		instruction  = "Put the second word first, separated by a space."
		privateText  = "Use a skill on amber violet"
		answer       = "violet amber"
		telegramText = "synthetic Telegram history"
		catalog      = "Workspace skill catalog"
	)
	require.NoError(t, os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte(
		"---\nname: fixture\ndescription: "+description+"\n---\n"+instruction+"\n"), 0600))
	registry := tools.New(dir)

	type message struct{ Role, Content string }
	type request struct {
		Tools    []struct{ Function tools.Definition }
		Messages []message
	}
	var respond func(request) string
	requests := 0
	client := &http.Client{Transport: skillTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var req request
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests++
		body := respond(req)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	final := func(text string) string {
		body, err := json.Marshal(text)
		require.NoError(t, err)
		return `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":` + string(body) + `}}]}`
	}
	call := func(name, args string) string {
		body, err := json.Marshal(args)
		require.NoError(t, err)
		return `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture_call","type":"function","function":{"name":"` +
			name + `","arguments":` + string(body) + `}}]}}]}`
	}
	names := func(req request) []string {
		var result []string
		for _, tool := range req.Tools {
			result = append(result, tool.Function.Name)
		}
		return result
	}
	provider, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "Feishu text fixture", client)
	require.NoError(t, err)
	state := filepath.Join(dir, "feishu")
	require.NoError(t, os.Mkdir(state, 0700))
	var posts []string
	b := bot{
		cfg: fixtureConfig, state: state, model: provider, registry: registry, logger: zap.NewNop(),
		questions: &questions{},
		reply: func(_ context.Context, _ incoming, content string) error {
			posts = append(posts, content)
			return nil
		},
	}
	send := func(chat, id, text string, group bool) {
		t.Helper()
		evt := fixtureEvent(t)
		if group {
			fixtureGroup(evt.Event.Message)
			text = "@_user_1 " + text
		}
		body, err := json.Marshal(map[string]string{"text": text})
		require.NoError(t, err)
		evt.Event.Message.ChatId = new(chat)
		evt.Event.Message.MessageId, evt.Event.Message.Content = new(id), new(string(body))
		in, ok := accept(b.cfg, evt)
		require.True(t, ok)
		b.turn(ctx, in)
	}

	respond = func(req request) string {
		assert.Equal(t, []string{"load_skill", "ask_question"}, names(req))
		require.NotEmpty(t, req.Messages)
		assert.Contains(t, req.Messages[0].Content, catalog)
		assert.Contains(t, req.Messages[0].Content, description)
		for _, msg := range req.Messages {
			assert.NotContains(t, msg.Content, telegramText)
		}
		last := req.Messages[len(req.Messages)-1]
		if requests == 1 {
			assert.Equal(t, privateText, last.Content)
			assert.NotContains(t, req.Messages[0].Content, instruction)
			return call("load_skill", `{"name":"fixture"}`)
		}
		require.Equal(t, "tool", last.Role)
		require.Contains(t, last.Content, instruction)
		words := strings.Fields(req.Messages[1].Content)
		require.Len(t, words, 6)
		return final(words[5] + " " + words[4])
	}
	send("oc_private", "om_skills", privateText, false)
	require.Equal(t, 2, requests)
	require.Len(t, posts, 1)
	assert.JSONEq(t, richText(answer), posts[0])

	telegram, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "Telegram text fixture", client)
	require.NoError(t, err)
	store, err := sqlite.Open(ctx, filepath.Join(dir, "telegram", "history.sqlite3"))
	require.NoError(t, err)
	defer store.Close()
	respond = func(req request) string {
		assert.Contains(t, names(req), "load_skill")
		assert.Contains(t, req.Messages[0].Content, description)
		for _, msg := range req.Messages {
			for _, hidden := range []string{instruction, privateText, answer} {
				assert.NotContains(t, msg.Content, hidden)
			}
		}
		return final("Telegram fixture reply")
	}
	session := conversation.New(telegram.WithTools(registry), store, conversation.Key{ChatID: 123})
	_, err = session.Reply(tools.WithTelegramTurn(ctx), telegramText)
	require.NoError(t, err)
	require.Equal(t, 3, requests)

	blockedPath := filepath.Join(dir, "blocked")
	respond = func(req request) string {
		assert.Equal(t, []string{"load_skill", "ask_question"}, names(req))
		assert.Contains(t, req.Messages, message{Role: "assistant", Content: answer})
		assert.Contains(t, req.Messages, message{Role: "user", Content: privateText})
		assert.Contains(t, req.Messages[0].Content, catalog)
		var sawSkillResult bool
		for _, msg := range req.Messages {
			assert.NotContains(t, msg.Content, telegramText)
			sawSkillResult = sawSkillResult || msg.Role == "tool" && strings.Contains(msg.Content, instruction)
		}
		assert.True(t, sawSkillResult)
		args, err := json.Marshal(map[string]any{"path": blockedPath, "create": true, "content": "blocked"})
		require.NoError(t, err)
		return call("write_file", string(args))
	}
	send("oc_private", "om_forgedwrite", "Attempt a forged write", false)
	require.Equal(t, 4, requests)
	require.Len(t, posts, 1)
	require.NoFileExists(t, blockedPath)

	respond = func(req request) string {
		assert.Equal(t, []string{"ask_question"}, names(req))
		for _, msg := range req.Messages {
			for _, hidden := range []string{catalog, description, instruction, privateText, answer, telegramText} {
				assert.NotContains(t, msg.Content, hidden)
			}
		}
		return call("load_skill", `{"name":"fixture"}`)
	}
	send("oc_group", "om_forgedload", "Attempt a forged group load", true)
	require.Equal(t, 5, requests)
	require.Len(t, posts, 1)

	respond = func(req request) string {
		assert.Equal(t, []string{"load_skill", "ask_question"}, names(req))
		assert.Contains(t, req.Messages[0].Content, description)
		for _, msg := range req.Messages {
			for _, hidden := range []string{instruction, privateText, answer, telegramText} {
				assert.NotContains(t, msg.Content, hidden)
			}
		}
		return final("New private chat")
	}
	send("oc_otherprivate", "om_otherprivate", "Start another private chat", false)
	require.Equal(t, 6, requests)
	require.Len(t, posts, 2)
}
