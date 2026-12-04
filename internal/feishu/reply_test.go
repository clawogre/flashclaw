package feishu

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sdkHTTPFunc func(*http.Request) (*http.Response, error)

func (f sdkHTTPFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestSDKFinalPostUsesOriginalChat(t *testing.T) {
	const content = `{"zh_cn":{"content":[[{"tag":"md","text":"synthetic\nanswer"}]]}}`
	const smileContent = `{"zh_cn":{"content":[[{"tag":"text","text":"你好  "},{"tag":"emotion","emoji_type":"SMILE"},{"tag":"text","text":" 👋"}]]}}`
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
					expected := content
					if len(targets) == 3 {
						expected = smileContent
					}
					assert.Equal(t, map[string]string{
						"receive_id": body["receive_id"],
						"msg_type":   "post",
						"content":    expected,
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
	group.id = "om_smile"
	require.NoError(t, sendPost(t.Context(), api, group, richText("你好  :feishu-SMILE: 👋")))
	assert.Equal(t, []string{"oc_private", "oc_group", "oc_private", "oc_group"}, targets)
	require.Len(t, dedupeIDs, 4)
	assert.NotEmpty(t, dedupeIDs[0])
	assert.Equal(t, dedupeIDs[0], dedupeIDs[2])
	assert.NotEqual(t, dedupeIDs[0], dedupeIDs[1])
	assert.NotEmpty(t, dedupeIDs[3])
	assert.NotEqual(t, dedupeIDs[1], dedupeIDs[3])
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
					if len(keys)%4 == 3 {
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						assert.Equal(t, "post", body.Type)
					} else {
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
		_, err := newProgressCards(api).create(t.Context(), in.id, progressPreparing)
		require.NoError(t, err)
		for number := 1; number <= 2; number++ {
			_, err := questionSender(api)(t.Context(), in, number, progressContent("synthetic question"))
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

	_, err := questionSender(api)(t.Context(), incoming{chat: "oc_mismatch", id: in.id}, 1, progressContent("wrong chat"))
	require.Error(t, err)
}
