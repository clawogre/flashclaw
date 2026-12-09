package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
)

type sdkHTTPFunc func(*http.Request) (*http.Response, error)

func (f sdkHTTPFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestSDKFinalPostUsesOriginalChat(t *testing.T) {
	const content = `{"zh_cn":{"content":[[{"tag":"md","text":"synthetic\nanswer"}]]}}`
	var targets, dedupeIDs []string
	api := lark.NewClient("cli_replyfixture", "fake-value",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, "feishu.example.invalid", req.URL.Host)
			assert.Equal(t, http.MethodPost, req.Method)
			data := `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			if req.URL.Path != "/open-apis/auth/v3/tenant_access_token/internal" {
				assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
				assert.Equal(t, "receive_id_type=chat_id", req.URL.RawQuery)
				var body map[string]string
				if assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) {
					assert.Equal(t, map[string]string{
						"receive_id": body["receive_id"],
						"msg_type":   "post",
						"content":    content,
						"uuid":       body["uuid"],
					}, body)
					targets = append(targets, body["receive_id"])
					dedupeIDs = append(dedupeIDs, body["uuid"])
				}
				data = `{"code":0,"data":{"message_id":"om_answer"}}`
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)),
				Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})))
	private, ok := accept(fixtureConfig, fixtureEvent(t))
	require.True(t, ok)
	event := fixtureEvent(t)
	fixtureGroup(event.Event.Message)
	event.Event.Message.MessageId = new("om_group")
	group, ok := accept(fixtureConfig, event)
	require.True(t, ok)
	for _, in := range []incoming{private, group, private} {
		require.NoError(t, sendPost(t.Context(), api, in, richText("synthetic\nanswer")))
	}
	assert.Equal(t, []string{"oc_private", "oc_group", "oc_private"}, targets)
	require.Len(t, dedupeIDs, 3)
	assert.NotEmpty(t, dedupeIDs[0])
	assert.Equal(t, dedupeIDs[0], dedupeIDs[2])
	assert.NotEqual(t, dedupeIDs[0], dedupeIDs[1])
}

func TestSDKReplyKeysDistinguishProgressQuestionsAndFinal(t *testing.T) {
	var keys []string
	api := lark.NewClient("cli_questionfixture", "fake-value",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			data := `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			if req.URL.Path != "/open-apis/auth/v3/tenant_access_token/internal" {
				var body struct {
					Type string `json:"msg_type"`
					UUID string `json:"uuid"`
				}
				if assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) {
					switch len(keys) {
					case 0, 4:
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						assert.Equal(t, "interactive", body.Type)
					case 3, 7:
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						assert.Equal(t, "post", body.Type)
					default:
						// The final mismatched-chat probe is also a question reply.
						assert.Equal(t, "/open-apis/im/v1/messages/om_source/reply", req.URL.Path)
						assert.Equal(t, "interactive", body.Type)
					}
					keys = append(keys, body.UUID)
				}
				data = `{"code":0,"data":{"message_id":"om_card","chat_id":"oc_group"}}`
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)),
				Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})))
	in := incoming{chat: "oc_group", id: "om_source"}
	for range 2 {
		_, err := newProgressCards(api).create(t.Context(), in.chat, in.id, 0, "08:00:00 🧠 合成过程")
		require.NoError(t, err)
		for number := 1; number <= 2; number++ {
			_, err := questionSender(api)(t.Context(), in, number, `{"elements":[{"tag":"div","text":{"tag":"plain_text","content":"synthetic question"}}]}`)
			require.NoError(t, err)
		}
		require.NoError(t, sendPost(t.Context(), api, in, richText("final")))
	}
	require.Len(t, keys, 8)
	assert.Equal(t, keys[:4], keys[4:])
	unique := make(map[string]bool)
	for _, key := range keys[:4] {
		assert.NotEmpty(t, key)
		unique[key] = true
	}
	assert.Len(t, unique, 4)

	_, err := questionSender(api)(t.Context(), incoming{chat: "oc_mismatch", id: in.id}, 1, `{"elements":[{"tag":"div","text":{"tag":"plain_text","content":"wrong chat"}}]}`)
	require.Error(t, err)
}

func TestOfflineFeishuSmilePost(t *testing.T) {
	const smileContent = `{"zh_cn":{"content":[[{"tag":"text","text":"你好  "},{"tag":"emotion","emoji_type":"SMILE"},{"tag":"text","text":"  👋"}]]}}`
	const smileOnlyContent = `{"zh_cn":{"content":[[{"tag":"emotion","emoji_type":"SMILE"}]]}}`
	const receipt = `{"code":0,"data":{"message_id":"om_answer"}}`
	for _, tc := range []struct {
		name        string
		status      int
		response    string
		waitErr     error
		payload     string
		wantSuccess bool
	}{
		{name: "mixed post accepted by fake", status: 200, response: receipt, wantSuccess: true},
		{name: "emotion only accepted by fake", status: 200, response: receipt, payload: smileOnlyContent, wantSuccess: true},
		{name: "transport error", waitErr: errors.New("fixture-secret")},
		{name: "timeout", waitErr: context.DeadlineExceeded},
		{name: "canceled", waitErr: context.Canceled},
		{name: "rate limit", status: 429, response: `{"code":99991400}`},
		{name: "unknown HTTP rejection", status: 400, response: `{"code":123456789,"msg":"invalid parameter fixture-secret"}`},
		{name: "unknown API rejection", status: 200, response: `{"code":123456789}`},
		{name: "server failure", status: 500, response: `{"code":123456789}`},
		{name: "gateway timeout", status: 504, response: `{"code":123456789}`},
		{name: "malformed envelope", status: 400, response: `{"code":123456789`},
		{name: "missing code and receipt", status: 200, response: `{}`},
		{name: "missing receipt", status: 200, response: `{"code":0}`},
		{name: "malformed receipt", status: 400, response: `{"code":123456789,"data":{"message_id":42}}`},
		{name: "error with receipt", status: 400, response: `{"code":123456789,"data":{"message_id":"om_answer"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, accepted := accept(fixtureConfig, fixtureEvent(t))
			require.True(t, accepted)
			content := tc.payload
			if content == "" {
				content = smileContent
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			posts := 0
			api := lark.NewClient("cli_failurefixture", "fake-value",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					assert.Equal(t, "feishu.example.invalid", req.URL.Host)
					assert.Equal(t, http.MethodPost, req.Method)
					status, data := http.StatusOK, `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
					if req.URL.Path != "/open-apis/auth/v3/tenant_access_token/internal" {
						posts++
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						assert.Equal(t, "receive_id_type=chat_id", req.URL.RawQuery)
						assert.Equal(t, "Bearer synthetic-token", req.Header.Get("Authorization"))
						var body map[string]string
						if assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) {
							assert.Equal(t, map[string]string{
								"receive_id": "oc_private",
								"msg_type":   "post",
								"content":    content,
								"uuid":       "d5084c312ad91745717a789c1749aafa",
							}, body)
						}
						if tc.waitErr != nil {
							if tc.waitErr == context.Canceled {
								cancel()
							}
							return nil, tc.waitErr
						}
						status, data = tc.status, tc.response
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)),
						Header: http.Header{"Content-Type": {"application/json"}}}, nil
				})))
			err := sendPost(ctx, api, in, content)
			if tc.wantSuccess {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, errPostUnconfirmed)
			}
			assert.Equal(t, 1, posts)
		})
	}
}

func TestBotFinalMarkdownPost(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reply      string
		content    string
		rejectPost bool
	}{
		{"marker only", ":feishu-SMILE:", `{"zh_cn":{"content":[[{"tag":"md","text":":feishu-SMILE:"}]]}}`, false},
		{"mixed plain text", "你好  :feishu-SMILE:  👋", `{"zh_cn":{"content":[[{"tag":"md","text":"你好  :feishu-SMILE:  👋"}]]}}`, false},
		{"Markdown and Unicode", "**你好** 👋 :feishu-SMILE:", `{"zh_cn":{"content":[[{"tag":"md","text":"**你好** 👋 :feishu-SMILE:"}]]}}`, false},
		{"literal brackets and rejection", "[OK] :feishu-SMILE: 👋", `{"zh_cn":{"content":[[{"tag":"md","text":"[OK] :feishu-SMILE: 👋"}]]}}`, true},
		{"subscript calls and bold", "**Run**\n\n```go\nhandlers[i](ctx)\n```\n\nThen `handlers[i](ctx)`.", `{"zh_cn":{"content":[[{"tag":"md","text":"**Run**\n\n\u0060\u0060\u0060go\nhandlers[i](ctx)\n\u0060\u0060\u0060\n\nThen \u0060handlers[i](ctx)\u0060."}]]}}`, false},
		{"indented code at start", "    handlers[i](ctx)\n\thandlers[j](ctx)\n\n    handlers[k](ctx)  ",
			`{"zh_cn":{"content":[[{"tag":"md","text":"    handlers[i](ctx)\n\thandlers[j](ctx)\n\n    handlers[k](ctx)  "}]]}}`, false},
		{"indented code between paragraphs", "Before\n    [inline](/doc)\n\n\thandlers[i](ctx)\n \t\n    [ref]: /doc <ssh://host>\n    <at user_id=\"all\"></at> ![pic](img_v3_fixture)\n[after](/doc)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"Before\n    [inline]\\(/doc)\n\n\thandlers[i](ctx)\n \t\n    [ref]: /doc <ssh://host>\n    \\<at user_id=\"all\">\\</at> \\!\\[pic](img_v3_fixture)\n[after]\\(/doc)"}]]}}`, false},
		{"indented list paragraph", "- First paragraph\n\n    [nested](/doc)\n\n[after](/doc)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- First paragraph\n\n    [nested]\\(/doc)\n\n[after]\\(/doc)"}]]}}`, false},
		{"indented list code and adjacent paragraph", "- Execute:\n\n      handlers[i](ctx)\n      handlers[j](ctx)\n\n      [ref]: /doc <ssh://host>\n      <at user_id=\"all\"></at> ![pic](img_v3_fixture)\n    [after](/doc)\n      [continuation](/doc)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- Execute:\n\n      handlers[i](ctx)\n      handlers[j](ctx)\n\n      [ref]: /doc <ssh://host>\n      \\<at user_id=\"all\">\\</at> \\!\\[pic](img_v3_fixture)\n    [after]\\(/doc)\n      [continuation]\\(/doc)"}]]}}`, false},
		{"list code cannot interrupt item paragraph", "- Execute:\n      [continuation](/doc)\n\n      handlers[i](ctx)\n[after](/doc)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- Execute:\n      [continuation]\\(/doc)\n\n      handlers[i](ctx)\n[after]\\(/doc)"}]]}}`, false},
		{"nested and ordered list code columns", "10. Outer\n    - Execute:\n\n        [nested](/doc)\n\n          handlers[i](ctx)\n    [outer](/doc)\n\n        handlers[j](ctx)\n11. [sibling](/doc)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"10. Outer\n    - Execute:\n\n        [nested]\\(/doc)\n\n          handlers[i](ctx)\n    [outer]\\(/doc)\n\n        handlers[j](ctx)\n11. [sibling]\\(/doc)"}]]}}`, false},
		{"indented code after closed fence", "```go\nhandlers[i](ctx)\n```\n    handlers[j](ctx)\n[after](/doc)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"\u0060\u0060\u0060go\nhandlers[i](ctx)\n\u0060\u0060\u0060\n    handlers[j](ctx)\n[after]\\(/doc)"}]]}}`, false},
		{"quoted tilde fence", "> ~~~go\n> handlers[i](ctx)\n> ~~~\n\n[manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"> ~~~go\n> handlers[i](ctx)\n> ~~~\n\n[manual]\\(/ref)"}]]}}`, false},
		{"quoted backtick fence", "> ```go\n> handlers[i](ctx)\n> ```\n\n[manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"> \u0060\u0060\u0060go\n> handlers[i](ctx)\n> \u0060\u0060\u0060\n\n[manual]\\(/ref)"}]]}}`, false},
		{"nested quote fence with Feishu extensions", "> > ~~~go\r\n>> handlers[i](ctx) <at user_id=\"fixture\"></at> ![pic](img_v3_fixture)\r\n> > ~~~\r\n> [manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"> > ~~~go\r\n>> handlers[i](ctx) \\<at user_id=\"fixture\">\\</at> \\!\\[pic](img_v3_fixture)\r\n> > ~~~\r\n> [manual]\\(/ref)"}]]}}`, false},
		{"quote fence inside list", "- > ~~~go\n  > handlers[i](ctx)\n  > ~~~\n  [manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- > ~~~go\n  > handlers[i](ctx)\n  > ~~~\n  [manual]\\(/ref)"}]]}}`, false},
		{"list fence inside quote", ">- ~~~go\n>   handlers[i](ctx)\n>   ~~~\n>   [manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":">- ~~~go\n>   handlers[i](ctx)\n>   ~~~\n>   [manual]\\(/ref)"}]]}}`, false},
		{"missing quote prefix ends fence", "> ```go\n> handlers[i](ctx)\n[manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"> \u0060\u0060\u0060go\n> handlers[i](ctx)\n[manual]\\(/ref)"}]]}}`, false},
		{"fence after list marker", "- ```go\n  handlers[i](ctx)\n  ```\n\n[manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- \u0060\u0060\u0060go\n  handlers[i](ctx)\n  \u0060\u0060\u0060\n\n[manual]\\(/ref)"}]]}}`, false},
		{"fence after same-line nested bullets", "- - ```go\n    handlers[i](ctx)\n    ```\n\n[manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- - \u0060\u0060\u0060go\n    handlers[i](ctx)\n    \u0060\u0060\u0060\n\n[manual]\\(/ref)"}]]}}`, false},
		{"same-line mixed lists with tab padding and sibling", "10.\t+\t~~~go\n\t\thandlers[i](ctx)\n\t\t   ~~~\n\n\t\t[inside](/ref)\n\t+ [sibling](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"10.\t+\t~~~go\n\t\thandlers[i](ctx)\n\t\t   ~~~\n\n\t\t[inside]\\(/ref)\n\t+ [sibling]\\(/ref)"}]]}}`, false},
		{"excess padding before nested fence", "- -     ~~~go\n    [manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- -     ~~~go\n    [manual]\\(/ref)"}]]}}`, false},
		{"nested ordered list fence and Feishu extensions", "- Outer\n\n  10. ~~~~go\n      - ~~~text\n      ~~~\n          ~~~~\n\n      handlers[i](ctx) <at user_id=\"all\"></at> ![pic](img_v3_fixture)\n       ~~~~~\n      [manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- Outer\n\n  10. ~~~~go\n      - ~~~text\n      ~~~\n          ~~~~\n\n      handlers[i](ctx) \\<at user_id=\"all\">\\</at> \\!\\[pic](img_v3_fixture)\n       ~~~~~\n      [manual]\\(/ref)"}]]}}`, false},
		{"list fence ends at dedent", "- Outer\n  - ```go\n    handlers[i](ctx)\n\n  [manual](/ref)\n  ```\n  handlers[j](ctx)\n  ```\n  [after](/doc)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"- Outer\n  - \u0060\u0060\u0060go\n    handlers[i](ctx)\n\n  [manual]\\(/ref)\n  \u0060\u0060\u0060\n  handlers[j](ctx)\n  \u0060\u0060\u0060\n  [after]\\(/doc)"}]]}}`, false},
		{"list marker inside indented code", "    - ```go\n    handlers[i](ctx)\n\n[manual](/ref)",
			`{"zh_cn":{"content":[[{"tag":"md","text":"    - \u0060\u0060\u0060go\n    handlers[i](ctx)\n\n[manual]\\(/ref)"}]]}}`, false},
		{"SSH command and bold", "**Clone**\n\n```sh\ngit clone git@example.org:team/repo.git\n```", `{"zh_cn":{"content":[[{"tag":"md","text":"**Clone**\n\n\u0060\u0060\u0060sh\ngit clone git@example.org:team/repo.git\n\u0060\u0060\u0060"}]]}}`, false},
		{"email", "Email user@example.org.", `{"zh_cn":{"content":[[{"tag":"md","text":"Email user@example.org."}]]}}`, false},
		{"one line", "One line.", `{"zh_cn":{"content":[[{"tag":"md","text":"One line."}]]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, accepted := accept(fixtureConfig, fixtureEvent(t))
			require.True(t, accepted)
			core, logs := observer.New(zap.WarnLevel)
			posts := 0
			api := markdownPostFixture(t, func(body map[string]string) {
				posts++
				assert.Equal(t, in.chat, body["receive_id"])
				assert.Equal(t, "d5084c312ad91745717a789c1749aafa", body["uuid"])
				assert.JSONEq(t, tc.content, body["content"])
			}, tc.rejectPost)
			b := bot{
				cfg: fixtureConfig, storage: testChannels(t), logger: zap.New(core),
				model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
					return tc.reply, nil
				}),
				reply: func(ctx context.Context, target incoming, content string) error {
					return sendPost(ctx, api, target, content)
				},
			}
			b.turn(t.Context(), in)
			assert.Equal(t, 1, posts)
			entries := logs.All()
			if tc.rejectPost {
				require.Len(t, entries, 1)
				assert.Equal(t, "Feishu reply failed", entries[0].Message)
				fields := entries[0].ContextMap()
				assert.Equal(t, "final_send_unconfirmed", fields["reason"])
				assert.NotContains(t, fmt.Sprint(fields), "fixture-secret")
			} else {
				assert.Empty(t, entries)
			}
		})
	}
}

func TestDebugMarkdownPost(t *testing.T) {
	for _, chat := range []string{"oc_private", "oc_group"} {
		t.Run(chat, func(t *testing.T) {
			const id = "om_debugpost"
			var posts []map[string]string
			api := markdownPostFixture(t, func(body map[string]string) {
				posts = append(posts, body)
			}, false)
			b := bot{cfg: fixtureConfig, logger: zap.NewNop(),
				reply: func(ctx context.Context, in incoming, content string) error {
					return sendPost(ctx, api, in, content)
				},
			}
			q := newInbox(t.Context(), b.cfg, b.turn)
			q.debug = b.debugCommand
			defer q.close()
			event := questionTextEvent(t, chat == "oc_group", chat, id, "", "/debug")
			in, accepted := accept(b.cfg, event)
			require.True(t, accepted, "debug fixture must pass event admission")
			require.Equal(t, id, in.id)
			require.NoError(t, b.receiver(q)(t.Context(), event))
			q.workers.Wait()

			require.Len(t, posts, 1)
			assert.Equal(t, chat, posts[0]["receive_id"])
			assert.Equal(t, "747571d7142cf4509145a075d99d90af", posts[0]["uuid"])
			var post struct {
				Zh struct {
					Content [][]struct{ Tag, Text string }
				} `json:"zh_cn"`
			}
			require.NoError(t, json.Unmarshal([]byte(posts[0]["content"]), &post))
			require.Len(t, post.Zh.Content, 1)
			require.Len(t, post.Zh.Content[0], 1)
			assert.Equal(t, "md", post.Zh.Content[0][0].Tag)
			assert.Contains(t, post.Zh.Content[0][0].Text, "空闲")
		})
	}
}

func markdownPostFixture(t *testing.T, capture func(map[string]string), reject bool) *lark.Client {
	t.Helper()
	return lark.NewClient("cli_markdownfixture", "fake-value",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, http.MethodPost, req.Method)
			if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
				return fixtureResponse(http.StatusOK, syntheticImageToken), nil
			}
			assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
			assert.Equal(t, "receive_id_type=chat_id", req.URL.RawQuery)
			var body map[string]string
			if assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) {
				assert.Equal(t, "post", body["msg_type"])
				capture(body)
			}
			if reject {
				return fixtureResponse(http.StatusBadRequest, `{"code":123456789,"msg":"fixture-secret"}`), nil
			}
			return fixtureResponse(http.StatusOK, `{"code":0,"data":{"message_id":"om_markdown"}}`), nil
		})))
}
