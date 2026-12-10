package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/chatcommands"
)

func menuCardChoices(t *testing.T, content string, labels []string) map[string]map[string]any {
	t.Helper()
	var card struct {
		Schema   string
		Elements json.RawMessage
		Config   struct {
			UpdateMulti bool `json:"update_multi"`
		}
		Body struct {
			Elements []struct {
				Tag, Type string
				Text      struct{ Tag, Content string }
				Actions   json.RawMessage
				Behaviors []struct {
					Type  string
					Value map[string]any
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(content), &card))
	assert.Equal(t, "2.0", card.Schema)
	assert.Empty(t, card.Elements)
	assert.True(t, card.Config.UpdateMulti)
	elements := card.Body.Elements
	require.NotEmpty(t, elements)
	assert.Equal(t, "div", elements[0].Tag)
	assert.Equal(t, "plain_text", elements[0].Text.Tag)
	assert.NotEmpty(t, elements[0].Text.Content)
	assert.Empty(t, elements[0].Actions)

	choices := make(map[string]map[string]any)
	actualLabels := make([]string, 0, len(elements)-1)
	for i, button := range elements[1:] {
		assert.Equal(t, "button", button.Tag)
		assert.Equal(t, "default", button.Type)
		assert.Equal(t, "plain_text", button.Text.Tag)
		assert.Empty(t, button.Actions)
		require.Len(t, button.Behaviors, 1)
		behavior := button.Behaviors[0]
		assert.Equal(t, "callback", behavior.Type)
		menu, ok := behavior.Value["menu"].(string)
		require.True(t, ok)
		assert.NotEmpty(t, menu)
		index := strconv.Itoa(i)
		assert.Equal(t, map[string]any{"menu": menu, "choice": index}, behavior.Value)
		choices[index] = behavior.Value
		actualLabels = append(actualLabels, button.Text.Content)
	}
	if labels != nil {
		assert.Equal(t, labels, actualLabels)
	}
	return choices
}

func TestFeishuCommandMenuPagedWire(t *testing.T) {
	var contents []string
	api := lark.NewClient("cli_pagedmenufixture", "synthetic-secret",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, http.MethodPost, req.Method)
			data := `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			if req.URL.Path != "/open-apis/auth/v3/tenant_access_token/internal" {
				assert.Equal(t, "/open-apis/im/v1/messages/om_source/reply", req.URL.Path)
				var body struct {
					Type    string `json:"msg_type"`
					Content string
				}
				if assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) {
					assert.Equal(t, "interactive", body.Type)
					contents = append(contents, body.Content)
				}
				data = `{"code":0,"data":{"message_id":"om_card","chat_id":"oc_group"}}`
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)),
				Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})))
	menus := newCommandMenus(fixtureConfig, func(ctx context.Context, in incoming, key, content string) (string, error) {
		return sendCard(ctx, api, in.id, in.chat, key, content)
	})
	var models []chatcommands.Action
	firstPageLabels := []string{"返回供应商列表"}
	for i := range menuPageSize + 1 {
		label := fmt.Sprintf("Fixture model %02d", i)
		models = append(models, chatcommands.Action{Label: label, Kind: "fixed"})
		if i < menuPageSize {
			firstPageLabels = append(firstPageLabels, label)
		}
	}
	longLabel := strings.Repeat("模", 65)
	models[menuPageSize].Label = longLabel
	firstPageLabels = append(firstPageLabels, "下一页")

	for page, labels := range [][]string{firstPageLabels, {"返回供应商列表", strings.Repeat("模", 64) + "…", "上一页"}} {
		menu := &commandMenu{
			source:  incoming{chat: "oc_group", id: "om_source", command: chatcommands.Models},
			heading: "Fixture catalog",
			choices: models,
			catalog: true,
		}
		require.NoError(t, menus.show(t.Context(), menu, page))
		require.Len(t, contents, page+1)
		choices := menuCardChoices(t, contents[page], labels)
		for _, choice := range choices {
			assert.Equal(t, menu.id, choice["menu"])
		}
		last := len(labels) - 1
		assert.Equal(t, chatcommands.Action{Label: labels[last], Kind: "page", Page: 1 - page}, menu.actions[last])
	}
}
