package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestGeminiProviderConfiguration(t *testing.T) {
	const key = "fixture-sensitive-value"
	for _, tc := range []struct {
		name, ref string
		provider  config.Provider
	}{
		{"missing key", "gemini-3-flash", config.Provider{}},
		{"multiline key", "gemini-3-flash", config.Provider{APIKey: key + "\ninvalid"}},
		{"custom endpoint", "gemini-3-flash", config.Provider{APIKey: key, BaseURL: "https://fixture.invalid/" + key}},
		{"foreign credentials", "gemini-3-flash", config.Provider{APIKey: key, AccessKeyID: key}},
		{"invalid path segment", "bad/model", config.Provider{APIKey: key}},
		{"credential as model", "gemini-" + key, config.Provider{APIKey: key}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.provider
			p.Backend = "google-gemini"
			cfg := config.Config{
				Providers: map[string]config.Provider{"studio": p},
				Model:     config.Model{Ref: "studio/" + tc.ref},
			}
			_, err := modelsFromConfig(cfg, "", nil, nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), key)
		})
	}
}

func TestGeminiTopicRoutingKeepsDefaultAndSummary(t *testing.T) {
	ctx := t.Context()
	_, channels := storetest.Open(t, t.TempDir())

	const fixtureKey = "fixture-gemini-api-key"
	var paths []string
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Host+r.URL.Path)
		assert.Empty(t, r.URL.Query().Get("key"))
		w := httptest.NewRecorder()
		switch r.URL.Host {
		case "generativelanguage.googleapis.com":
			assert.Equal(t, fixtureKey, r.Header.Get("x-goog-api-key"))
			assert.Empty(t, r.Header.Get("Authorization"))
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, fixtureKey)
				break
			}
			defer r.Body.Close()
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			assert.Contains(t, string(raw), "prior default answer")
			assert.Contains(t, string(raw), "selected topic")
			assert.Contains(t, string(raw), `"thinkingLevel":"Custom-Level"`)
			assert.NotContains(t, string(raw), fixtureKey)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Gemini answer\"}]},\"finishReason\":\"STOP\"}]}\n\n")
		case "chat.invalid", "summary.invalid":
			assert.Empty(t, r.Header.Get("x-goog-api-key"))
			defer r.Body.Close()
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"prior default answer"}}]}`)
		default:
			t.Errorf("unexpected fixture host %s", r.URL.Host)
		}
		return w.Result(), nil
	})

	cfg := config.Config{
		Providers: map[string]config.Provider{
			"chat":    {Backend: "openai-compatible", BaseURL: "https://chat.invalid/v1", APIKey: "fixture-chat"},
			"studio":  {Backend: "google-gemini", APIKey: fixtureKey, Models: []string{" models/gemini-3-flash ", "gemini-3-flash", "gemini-3-pro-image"}},
			"summary": {Backend: "openai-compatible", BaseURL: "https://summary.invalid/v1", APIKey: "fixture-summary"},
		},
		Model:        config.Model{Ref: "chat/shared"},
		SummaryModel: &config.Model{Ref: "summary/shared"},
	}
	router, err := modelsFromConfig(cfg, "test instructions", nil, nil)
	require.NoError(t, err)
	assert.True(t, router.ProviderUsesAIStudio("studio"))
	assert.Empty(t, paths)

	entries, stale, err := router.ModelCatalog(ctx, "studio")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), fixtureKey)
	assert.False(t, stale)
	assert.Equal(t, []model.CatalogEntry{{ID: "gemini-3-flash"}, {ID: "gemini-3-pro-image"}}, entries)
	_, err = router.ResolveTopicModel("studio/gemini-3-pro-image", "default")
	require.NoError(t, err)
	_, err = router.ResolveTopicModel("studio/models/gemini-3-flash", "default")
	require.NoError(t, err)
	require.Len(t, paths, 1)

	key := conversation.Key{ChatID: -123, ThreadID: 4}
	store := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
	session := conversation.New(router, store, key)
	_, err = session.Reply(ctx, "before selection")
	require.NoError(t, err)
	require.NoError(t, store.SetTopicModel(ctx, key, "studio/gemini-3-flash", "Custom-Level"))
	assert.Len(t, paths, 2)
	reply, err := session.Reply(ctx, "selected topic")
	require.NoError(t, err)
	assert.Equal(t, "Gemini answer", reply)
	otherKey := conversation.Key{ChatID: key.ChatID, ThreadID: 5}
	other := storetest.Bind(t, channels, storetest.TelegramIdentity(otherKey), otherKey).History
	otherTopic := conversation.New(router, other, otherKey)
	_, err = otherTopic.Reply(ctx, "default topic")
	require.NoError(t, err)
	_, err = router.Summarize(ctx, "compaction fixture")
	require.NoError(t, err)
	assert.Equal(t, "chat/shared", router.DefaultModelRef())
	assert.Equal(t, []string{
		"generativelanguage.googleapis.com/v1beta/models",
		"chat.invalid/v1/chat/completions",
		"generativelanguage.googleapis.com/v1beta/models/gemini-3-flash:streamGenerateContent",
		"chat.invalid/v1/chat/completions",
		"summary.invalid/v1/chat/completions",
	}, paths)
}
