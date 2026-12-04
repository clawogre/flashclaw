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
