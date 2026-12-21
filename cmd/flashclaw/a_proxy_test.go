package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
)

func TestAProxyProvider(t *testing.T) {
	const key = "synthetic-fixture"
	var discover, infer, redirected atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			assert.Equal(t, http.MethodGet, r.Method)
			switch discover.Add(1) {
			case 1:
				_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"AutoFixture","asi_request_policy":{"reasoning_efforts":["high","persistent"]} ,"reasoning":{"supported_efforts":["low"]}},{"id":"fixture-chat","input_modalities":["text","image"]},{"id":"fixture-image","input_modalities":["text"],"output_modalities":["image"]}]}`)
			case 2:
				http.Redirect(w, r, "/v1/unexpected", http.StatusTemporaryRedirect)
			default:
				http.Error(w, "invalid synthetic credential", http.StatusUnauthorized)
			}
		case "/v1/responses":
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
			var body struct {
				Model  string
				Stream bool
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.True(t, body.Stream)
			if infer.Add(1) > 1 {
				http.Error(w, "invalid synthetic credential", http.StatusUnauthorized)
				return
			}
			assert.Equal(t, "AutoFixture", body.Model)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Fixture reply"}]}]}}`+"\n\n")
		default:
			redirected.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := config.Config{
		Providers: map[string]config.Provider{
			"loopback": {Backend: "a-proxy", BaseURL: server.URL + "/v1/", APIKey: key, Models: []string{"manual"}},
			"existing": {Backend: "x-proxy"},
		},
		Model: config.Model{Ref: "existing/example"},
	}
	router, err := modelsFromConfig(cfg, "Fixture prompt", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "existing/example", router.DefaultModelRef())
	assert.Zero(t, discover.Load(), "startup does not query models")
	assert.Zero(t, infer.Load(), "startup does not run inference")
	ctx := t.Context()
	entries, cached, err := router.ModelCatalog(ctx, "loopback")
	require.NoError(t, err)
	assert.False(t, cached)
	assert.Equal(t, []model.CatalogEntry{{ID: "AutoFixture", Efforts: []string{"high"}}, {ID: "fixture-chat"}, {ID: "fixture-image"}, {ID: "manual"}}, entries)
	_, err = router.ResolveTopicModel("loopback/fixture-image", "default")
	require.NoError(t, err)
	_, cached, err = router.ModelCatalog(ctx, "loopback")
	require.ErrorContains(t, err, "HTTP 307")
	assert.True(t, cached)
	assert.Zero(t, redirected.Load())
	_, _, err = router.ModelCatalog(ctx, "loopback")
	require.ErrorIs(t, err, codex.ErrProxyAuthentication)
	selected, err := router.ResolveTopicModel("loopback/AutoFixture", "default")
	require.NoError(t, err)
	messages := []conversation.Message{{Role: "user", Content: "fixture"}}
	reply, err := selected.Complete(ctx, messages)
	require.NoError(t, err)
	assert.Equal(t, "Fixture reply", reply)
	_, err = selected.Complete(ctx, messages)
	require.ErrorIs(t, err, codex.ErrProxyAuthentication)
	assert.NotContains(t, err.Error(), key)

	for _, base := range []string{"", "https://example.invalid/v1", "http://localhost/v1", "http://127.0.0.1/v1?key=fixture"} {
		_, err := codex.NewAProxy(base, key)
		require.ErrorContains(t, err, "numeric loopback")
	}
	_, err = codex.NewAProxy(server.URL+"/v1", key+"\n")
	require.ErrorContains(t, err, "single-line")
	assert.NotContains(t, err.Error(), key)
}
