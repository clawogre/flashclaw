package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

type skillTransport func(*http.Request) (*http.Response, error)

func (f skillTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFeishuAuthorizedSkillTurns(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	skill := filepath.Join(dir, "skills", "fixture")
	require.NoError(t, os.MkdirAll(skill, 0700))
	const (
		description    = "Reverse a two-word phrase"
		instruction    = "Put the second word first, separated by a space."
		telegramText   = "synthetic Telegram history"
		telegramAnswer = "synthetic Telegram reply"
		catalog        = "Workspace skill catalog"
	)
	require.NoError(t, os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte(
		"---\nname: fixture\ndescription: "+description+"\n---\n"+instruction+"\n"), 0600))
	registry := tools.New(dir)

	type message struct{ Role, Content string }
	type request struct {
		Tools    []struct{ Function tools.Definition }
		Messages []message
	}
	type response func(request) (string, error)
	var responses []response
	var requests []request
	var requestCount int
	client := &http.Client{Transport: skillTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		requestCount++
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, fmt.Errorf("decode fixture model request: %w", err)
		}
		requests = append(requests, req)
		if len(responses) == 0 {
			return nil, fmt.Errorf("unexpected fixture model request")
		}
		respond := responses[0]
		responses = responses[1:]
		body, err := respond(req)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	static := func(body string) response {
		return func(request) (string, error) { return body, nil }
	}
	finalBody := func(text string) string {
		body, _ := json.Marshal(text)
		return `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":` + string(body) + `}}]}`
	}
	final := func(text string) response {
		return static(finalBody(text))
	}
	call := func(name, args string) response {
		body, err := json.Marshal(args)
		require.NoError(t, err)
		return static(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture_call","type":"function","function":{"name":"` +
			name + `","arguments":` + string(body) + `}}]}}]}`)
	}
	useSkill := func(req request) (string, error) {
		if len(req.Messages) < 3 {
			return "", fmt.Errorf("fixture skill result is missing")
		}
		last := req.Messages[len(req.Messages)-1]
		words := strings.Fields(strings.TrimPrefix(req.Messages[1].Content, "Use a skill on "))
		if last.Role != "tool" || !strings.Contains(last.Content, instruction) || len(words) != 2 {
			return "", fmt.Errorf("fixture skill could not reverse the phrase")
		}
		return finalBody(words[1] + " " + words[0]), nil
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
	type post struct {
		Chat    string `json:"receive_id"`
		Type    string `json:"msg_type"`
		Content string `json:"content"`
	}
	var posts []post
	api := lark.NewClient(fixtureConfig.AppID, fixtureConfig.AppSecret,
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			var body string
			switch req.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				body = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			case "/open-apis/im/v1/messages":
				assert.Equal(t, http.MethodPost, req.Method)
				assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
				var sent post
				if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
					return nil, fmt.Errorf("decode fixture Feishu post: %w", err)
				}
				posts = append(posts, sent)
				body = `{"code":0,"data":{"message_id":"om_fixtureanswer"}}`
			default:
				return nil, fmt.Errorf("unexpected fixture Feishu endpoint: %s", req.URL.Path)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})))
	b := bot{
		cfg: fixtureConfig, storage: testChannels(t), model: provider, registry: registry, logger: zap.NewNop(),
		questions: &questions{},
		reply: func(ctx context.Context, in incoming, content string) error {
			return sendPost(ctx, api, in, content)
		},
	}
	q := newInbox(ctx, b.cfg, b.turn)
	defer q.close()
	receive := b.receiver(q)
	event := func(chat, id, text string, group bool) *larkim.P2MessageReceiveV1 {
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
		return evt
	}
	run := func(evt *larkim.P2MessageReceiveV1, script ...response) ([]request, []post) {
		t.Helper()
		requests, posts, responses, requestCount = nil, nil, script, 0
		require.NoError(t, receive(ctx, evt))
		// Only this test goroutine submits. Join all work before reading captures
		// or changing the script, including when a rejected event queues nothing.
		q.workers.Wait()
		require.Empty(t, responses)
		require.Equal(t, len(script), requestCount)
		require.Len(t, requests, len(script))
		return requests, posts
	}
	checkFeishu := func(req request, hidden ...string) {
		t.Helper()
		require.ElementsMatch(t, []string{"load_skill", "read_file", "write_file", "query_command", "ask_question", "do_nothing", "get_image", "import_image", "wait_for", "manage_ticker"}, names(req))
		require.NotEmpty(t, req.Messages)
		assert.Equal(t, "system", req.Messages[0].Role)
		assert.Contains(t, req.Messages[0].Content, catalog)
		assert.Contains(t, req.Messages[0].Content, `"fixture"`)
		assert.Contains(t, req.Messages[0].Content, description)
		assert.NotContains(t, req.Messages[0].Content, instruction)
		for _, msg := range req.Messages {
			for _, text := range hidden {
				assert.NotContains(t, msg.Content, text)
			}
		}
	}

	telegram, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "Telegram text fixture", client)
	require.NoError(t, err)
	key := conversation.Key{ChatID: 123}
	bound := storetest.Bind(t, b.storage, storetest.TelegramIdentity(key), key)
	session := conversation.New(telegram.WithTools(registry), bound.History, key)
	telegramTurn := func(text, answer string) request {
		t.Helper()
		requests, responses, requestCount = nil, []response{final(answer)}, 0
		reply, err := session.Reply(tools.WithTelegramTurn(ctx), text)
		require.NoError(t, err)
		require.Equal(t, answer, reply)
		require.Empty(t, responses)
		require.Equal(t, 1, requestCount)
		require.Len(t, requests, 1)
		req := requests[0]
		assert.Contains(t, names(req), "load_skill")
		require.NotEmpty(t, req.Messages)
		assert.Contains(t, req.Messages[0].Content, description)
		return req
	}
	telegramTurn(telegramText, telegramAnswer)

	const privateText = "Use a skill on amber violet"
	const groupText = "Use a skill on cedar maple"
	const privateAnswer = "violet amber"
	const groupAnswer = "maple cedar"
	chats := []struct {
		chat, text, answer, otherText, otherAnswer string
		group                                      bool
	}{
		{"oc_private", privateText, privateAnswer, groupText, groupAnswer, false},
		{"oc_group", groupText, groupAnswer, privateText, privateAnswer, true},
	}
	for _, tc := range chats {
		reqs, sent := run(event(tc.chat, "om_skill"+tc.chat[3:], tc.text, tc.group),
			call("load_skill", `{"name":"fixture"}`), useSkill)
		hidden := []string{tc.otherText, tc.otherAnswer, telegramText, telegramAnswer}
		for _, req := range reqs {
			checkFeishu(req, hidden...)
		}
		assert.Equal(t, []message{{Role: "user", Content: tc.text}}, reqs[0].Messages[1:])
		require.NotEmpty(t, reqs[1].Messages)
		loaded := reqs[1].Messages[len(reqs[1].Messages)-1]
		assert.Equal(t, "tool", loaded.Role)
		assert.Contains(t, loaded.Content, instruction)
		require.Equal(t, []post{{Chat: tc.chat, Type: "post", Content: richText(tc.answer)}}, sent)
	}
	for _, tc := range chats {
		hidden := []string{tc.otherText, tc.otherAnswer, telegramText, telegramAnswer}
		followup := "Repeat your previous answer"
		reqs, sent := run(event(tc.chat, "om_followup"+tc.chat[3:], followup, tc.group), final(tc.answer))
		checkFeishu(reqs[0], hidden...)
		assert.Contains(t, reqs[0].Messages, message{Role: "user", Content: tc.text})
		assert.Contains(t, reqs[0].Messages, message{Role: "assistant", Content: tc.answer})
		assert.Equal(t, message{Role: "user", Content: followup}, reqs[0].Messages[len(reqs[0].Messages)-1])
		assert.True(t, slices.ContainsFunc(reqs[0].Messages, func(msg message) bool {
			return msg.Role == "tool" && strings.Contains(msg.Content, instruction)
		}), "follow-up should replay the saved skill result")

		require.Equal(t, []post{{Chat: tc.chat, Type: "post", Content: richText(tc.answer)}}, sent)

		reqs, sent = run(event(tc.chat, "om_forged"+tc.chat[3:], "Try a forged tool call", tc.group),
			call("exec_command", `{}`), func(req request) (string, error) {
				last := req.Messages[len(req.Messages)-1]
				if last.Role != "tool" || !strings.Contains(last.Content, "tool is not available") {
					return "", fmt.Errorf("missing unavailable-tool result")
				}
				return finalBody("Tool unavailable"), nil
			})
		checkFeishu(reqs[0], hidden...)
		checkFeishu(reqs[1], hidden...)
		require.Equal(t, []post{{Chat: tc.chat, Type: "post", Content: richText("Tool unavailable")}}, sent)
	}

	reqs, sent := run(event("oc_otherprivate", "om_otherprivate", "Start another private chat", false), final("New private chat"))
	checkFeishu(reqs[0], instruction, privateText, privateAnswer, groupText, groupAnswer, telegramText, telegramAnswer)
	require.Equal(t, []post{{Chat: "oc_otherprivate", Type: "post", Content: richText("New private chat")}}, sent)

	deniedSender := event("oc_group", "om_deniedsender", groupText, true)
	deniedSender.Event.Sender.SenderId.OpenId = new("ou_other")
	missingMention := event("oc_group", "om_nomentions", groupText, true)
	missingMention.Event.Message.Mentions = nil
	wrongApp := event("oc_private", "om_wrongapp", privateText, false)
	wrongApp.EventV2Base.Header.AppID = "cli_other"
	for _, evt := range []*larkim.P2MessageReceiveV1{
		deniedSender,
		event("oc_unlisted", "om_unlisted", groupText, true),
		missingMention,
		wrongApp,
		event("oc_group", "om_wrongsource", privateText, false),
	} {
		_, sent := run(evt)
		assert.Empty(t, sent)
	}

	req := telegramTurn("Continue the Telegram turn", "Telegram followup reply")
	assert.Contains(t, req.Messages, message{Role: "user", Content: telegramText})
	assert.Contains(t, req.Messages, message{Role: "assistant", Content: telegramAnswer})
	for _, msg := range req.Messages {
		for _, hidden := range []string{instruction, privateText, privateAnswer, groupText, groupAnswer} {
			assert.NotContains(t, msg.Content, hidden)
		}
	}
}
