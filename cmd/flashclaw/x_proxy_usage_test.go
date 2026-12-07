package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/config"
)

func TestXProxyProviderUsage(t *testing.T) {
	const process = "本次代理进程用量（代理重启后重新统计）"
	const noQuota = "账号额度暂不可用。"
	const failure = "查询失败。"
	for _, tc := range []struct {
		name, body string
		status     int
		want       []string
	}{
		{name: "shared quota, unlimited pool and live rejection", body: `{
			"object":"usage",
			"quota":{"resets_at":1767225600,"pools":[
				{"name":"basic","limit":120,"used":7.5,"remaining":112.5,"unlimited":false},
				{"name":"extra","limit":-1,"used":0,"remaining":-1,"unlimited":true}]},
			"models":[
				{"model":"Model-A[Chat]","quota_limit":120,"quota_used":7.5,"quota_remaining":112.5,"live_limited":true},
				{"model":"Model-B[Chat]","quota_limit":120,"quota_used":7.5,"quota_remaining":112.5,"depleted":true,"live_limited":false}],
			"observed":[{"model":"model-a","requests":3,"errors":2,"input_tokens":90,"output_tokens":12},
				{"model":"model-b","requests":1,"errors":0,"input_tokens":33,"output_tokens":9}]}`, want: []string{
			"账号额度",
			"basic：总额 120，已用 7.5，剩余 112.5，下次重置 2026-01-01 00:00:00 UTC",
			"extra：不限额，下次重置 2026-01-01 00:00:00 UTC",
			"Model-A[Chat]：代理已观测到额度拒绝；账号额度缓存可能尚未更新。",
			process, "model-a：成功 3，错误 2，输入 Token 90，输出 Token 12", "model-b：成功 1，错误 0，输入 Token 33，输出 Token 9",
		}},
		{name: "only observed", body: `{"object":"usage","observed":[{"model":"model-z","requests":0,"errors":1,"input_tokens":0,"output_tokens":0}]}`,
			want: []string{"账号额度", noQuota, process, "model-z：成功 0，错误 1，输入 Token 0，输出 Token 0"}},
		{name: "empty observed", body: `{"object":"usage","observed":[]}`, want: []string{"账号额度", noQuota, process, "暂无记录。"}},
		{name: "HTTP error", status: http.StatusServiceUnavailable, body: "private fixture payload", want: []string{failure}},
		{name: "redirect not followed", status: http.StatusFound, want: []string{failure}},
		{name: "malformed JSON", body: `{"object":`, want: []string{failure}},
		{name: "wrong object", body: `{"object":"list","observed":[]}`, want: []string{failure}},
		{name: "missing observed", body: `{"object":"usage"}`, want: []string{failure}},
		{name: "missing numeric field", body: `{"object":"usage","observed":[{"model":"model-z","requests":3}]}`, want: []string{failure}},
		{name: "oversized body", body: `{"object":"usage","observed":[]}` + strings.Repeat(" ", 257<<10), want: []string{failure}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/v1/usage", r.URL.Path)
				assert.Empty(t, r.URL.RawQuery)
				assert.Empty(t, r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Accept"))
				if tc.status == http.StatusFound && r.URL.Path == "/v1/usage" {
					w.Header().Set("Location", "/elsewhere")
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			cfg := config.Config{
				Providers: map[string]config.Provider{"local": {Backend: "x-proxy", BaseURL: server.URL + "/v1/"}},
				Model:     config.Model{Ref: "local/Fixture[Chat]"},
			}
			router, err := modelsFromConfig(cfg, "Fixture prompt", nil, nil)
			require.NoError(t, err)
			assert.Zero(t, calls.Load(), "loading configuration must not query usage")
			for range 2 {
				usage, err := router.ProviderUsage(t.Context(), "local")
				if tc.want[0] == failure {
					require.Error(t, err)
					assert.NotContains(t, err.Error(), "private fixture payload")
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tc.want, chatcommands.UsageLines(usage, err))
			}
			assert.EqualValues(t, 2, calls.Load(), "every click queries the proxy without FlashClaw caching")
		})
	}
}
