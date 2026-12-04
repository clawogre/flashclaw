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

func TestSDKPostRepliesToSourceWithoutThread(t *testing.T) {
	var replyPaths, dedupeIDs []string
	api := lark.NewClient("cli_replyfixture", "fake-value",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, "feishu.example.invalid", req.URL.Host)
			assert.Equal(t, http.MethodPost, req.Method)
			var data string
			if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
				data = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			} else {
				replyPaths = append(replyPaths, req.URL.Path)
				var body struct {
					MsgType       string `json:"msg_type"`
					Content       string `json:"content"`
					ReplyInThread *bool  `json:"reply_in_thread"`
					UUID          string `json:"uuid"`
				}
				if assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) {
					assert.Equal(t, "post", body.MsgType)
					assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"text","text":"hello"}]]}}`, body.Content)
					if assert.NotNil(t, body.ReplyInThread) {
						assert.False(t, *body.ReplyInThread)
					}
					dedupeIDs = append(dedupeIDs, body.UUID)
				}
				data = `{"code":0,"data":{"message_id":"om_answer"}}`
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)),
				Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})))
	for _, source := range []string{"om_first", "om_first", "om_second"} {
		require.NoError(t, sendPost(t.Context(), api, source, richText("hello")))
	}
	assert.Equal(t, []string{
		"/open-apis/im/v1/messages/om_first/reply",
		"/open-apis/im/v1/messages/om_first/reply",
		"/open-apis/im/v1/messages/om_second/reply",
	}, replyPaths)
	require.Len(t, dedupeIDs, 3)
	assert.NotEmpty(t, dedupeIDs[0])
	assert.Equal(t, dedupeIDs[0], dedupeIDs[1])
	assert.NotEqual(t, dedupeIDs[0], dedupeIDs[2])
}

func TestSDKReplyKeysDistinguishProgressQuestionsAndFinal(t *testing.T) {
	var keys []string
	api := lark.NewClient("cli_questionfixture", "fake-value",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			data := `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			if req.URL.Path != "/open-apis/auth/v3/tenant_access_token/internal" {
				assert.Equal(t, "/open-apis/im/v1/messages/om_source/reply", req.URL.Path)
				var body struct {
					Type string `json:"msg_type"`
					UUID string `json:"uuid"`
				}
				if assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) {
					if len(keys)%4 == 3 {
						assert.Equal(t, "post", body.Type)
					} else {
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
		require.NoError(t, sendPost(t.Context(), api, in.id, richText("final")))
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
