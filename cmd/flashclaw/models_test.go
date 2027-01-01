package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tools"
)

func TestProviderMenuLabels(t *testing.T) {
	for _, tc := range []struct {
		id, backend, label string
	}{
		{"chatgpt", "codex-oauth", "ChatGPT (chatgpt)"},
		{"custom-chat", "codex-oauth", "ChatGPT (custom-chat)"},
		{"x-proxy", "x-proxy", "X-Proxy (x-proxy)"},
		{"custom-proxy", "x-proxy", "X-Proxy (custom-proxy)"},
		{"chatgpt", "openai-compatible", "chatgpt"},
		{"ark-agent-plan", "ark-agent-plan", "Ark Agent Plan (ark-agent-plan)"},
	} {
		t.Run(tc.backend+"/"+tc.id, func(t *testing.T) {
			source := turnModels{providers: map[string]configuredProvider{
				tc.id: {connection: config.Provider{Backend: tc.backend}, catalog: model.NewCatalog([]string{"fixture"}, nil)},
			}}
			for _, kind := range []string{"catalog", "usage"} {
				assert.Equal(t, []chatcommands.Action{{Label: tc.label, Kind: kind, Value: tc.id}}, chatcommands.ProvidersFor(source, kind))
			}
			heading, choices := chatcommands.Catalog(t.Context(), source, tc.id)
			want := "供应商 " + tc.label
			assert.Equal(t, want, heading)
			require.Len(t, choices, 1)
			assert.Equal(t, "fixture", choices[0].Label)
			assert.Equal(t, tc.id+"/fixture", choices[0].Value)
		})
	}
}

func TestSummaryModelRoutesWithoutChatFallback(t *testing.T) {
	var sequence []string
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var req struct {
			Model    string                 `json:"model"`
			Messages []conversation.Message `json:"messages"`
			Tools    []json.RawMessage      `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
			t.Fatalf("bad request: %v", err)
		}
		seq := r.URL.Hostname() + ":" + req.Model + ":" + req.Messages[1].Content
		sequence = append(sequence, seq)
		res := httptest.NewRecorder()
		if r.URL.Hostname() == "summary.invalid" {
			wantPrompt := conversation.CompactionPrompt
			if req.Messages[1].Content == "memory" {
				wantPrompt = conversation.MemorySummaryPrompt
			}
			if len(req.Tools) != 0 || r.Header.Get("Authorization") != "Bearer summary-key" || req.Messages[0].Content != wantPrompt {
				t.Fatalf("summary request was not isolated: %+v", req)
			}
		} else if !strings.HasPrefix(req.Messages[0].Content, "chat system prompt\n\nWorkspace skill catalog") ||
			!strings.HasSuffix(req.Messages[0].Content, "\n[]") ||
			r.Header.Get("Authorization") != "Bearer chat-key" || len(req.Tools) != 4 {
			t.Fatalf("incorrect chat routing: %+v", req)
		}
		if req.Messages[1].Content == "fail" {
			res.WriteHeader(503)
		} else {
			_, _ = io.WriteString(res, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
		}
		return res.Result(), nil
	})
	cfg := config.Config{
		Providers: map[string]config.Provider{
			"chat":    {Backend: "openai-compatible", BaseURL: "https://chat.invalid/v1", APIKey: "chat-key"},
			"summary": {Backend: "openai-compatible", BaseURL: "https://summary.invalid/v1", APIKey: "summary-key"},
		},
		Model:        config.Model{Ref: "chat/chat-model"},
		SummaryModel: &config.Model{Ref: "summary/summary-model"},
	}
	p, err := modelsFromConfig(cfg, "chat system prompt", tools.New(t.TempDir()), nil)
	require.NoError(t, err)
	ctx := t.Context()
	if _, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "chat"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Summarize(ctx, "compact"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SummarizeDailyMemory(ctx, "memory", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Summarize(ctx, "fail"); err == nil {
		t.Fatal("failed summary was accepted")
	}
	want := []string{"chat.invalid:chat-model:chat", "summary.invalid:summary-model:compact", "summary.invalid:summary-model:memory", "summary.invalid:summary-model:fail"}
	require.Equal(t, want, sequence, "requests: %v", sequence)
}

func TestConfiguredImageSummariesUseSelectedEndpoint(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	_, channels := storetest.Open(t, dir)
	key := conversation.Key{ChatID: 42}
	images := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).Images
	var fixture bytes.Buffer
	require.NoError(t, png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 8, 8))))
	id, err := images.Put(ctx, &fixture)
	require.NoError(t, err)
	ctx = conversation.WithImageStore(ctx, images)
	var calls []string
	var failMemory bool
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var req struct {
			Model           string
			ReasoningEffort string `json:"reasoning_effort"`
			Tools           []json.RawMessage
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		calls = append(calls, r.URL.Hostname()+":"+req.Model+":"+req.ReasoningEffort)
		if r.URL.Hostname() == "memory.invalid" {
			require.Empty(t, req.Tools)
		}
		w := httptest.NewRecorder()
		if failMemory {
			w.WriteHeader(http.StatusBadRequest)
			return w.Result(), nil
		}
		if _, err := io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
		return w.Result(), nil
	})
	const yamlConfig = `
providers:
  chat: {backend: openai-compatible, base_url: "https://chat.invalid/v1", api_key: fixture}
  summary: {backend: openai-compatible, base_url: "https://summary.invalid/v1", api_key: fixture}
  mem: {backend: openai-compatible, base_url: "https://memory.invalid/v1", api_key: fixture}
model:
  reasoning_effort: high
  ref: chat/chat-unknown
  image_tokens_per_image: 100
memory_model:
  ref: mem/memory-unknown
  reasoning_effort: low
summary_model:
  reasoning_effort: medium
  ref: summary/summary-unknown
  image_tokens_per_image: 190000
`
	path := filepath.Join(dir, "fixture.yaml")
	require.NoError(t, os.WriteFile(path, []byte(fixtureVikingYAML+yamlConfig), 0600))
	cfg, err := config.Load(path)
	require.NoError(t, err)
	const chat = "chat.invalid:chat-unknown:high"
	const summary = "summary.invalid:summary-unknown:medium"
	const mem = "memory.invalid:memory-unknown:low"
	for _, tc := range []struct {
		name                    string
		compact, extract        *config.Model
		wantCompact, wantMemory string
	}{
		{"all configured", cfg.SummaryModel, cfg.MemoryModel, summary, mem},
		{"memory only", nil, cfg.MemoryModel, chat, mem},
		{"summary only", cfg.SummaryModel, nil, summary, summary},
		{"chat only", nil, nil, chat, chat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := cfg
			local.SummaryModel, local.MemoryModel = tc.compact, tc.extract
			providers, err := modelsFromConfig(local, "", nil, nil)
			require.NoError(t, err)
			calls = nil
			_, err = providers.Complete(ctx, []conversation.Message{{Role: "user", ImageIDs: []string{id}}})
			require.NoError(t, err)
			_, err = providers.SummarizeWithImages(ctx, "Compact", []string{id})
			require.NoError(t, err)
			_, err = providers.SummarizeDailyMemory(ctx, "Daily", []string{id})
			require.NoError(t, err)
			_, err = providers.SummarizeDailyMemory(ctx, "Extract", nil)
			require.NoError(t, err)
			require.Equal(t, []string{chat, tc.wantCompact, tc.wantMemory, tc.wantMemory}, calls)
			calls = nil
			failMemory = true
			defer func() { failMemory = false }()
			_, err = providers.SummarizeDailyMemory(ctx, "Extract", nil)
			require.Error(t, err)
			require.Equal(t, []string{tc.wantMemory}, calls)
		})
	}
}

func counterTestProviders() map[string]config.Provider {
	return map[string]config.Provider{
		"public":     {Backend: "openai-compatible", BaseURL: "https://api.openai.com/v1", APIKey: "fixture"},
		"compatible": {Backend: "openai-compatible", BaseURL: "https://summary.invalid/v1", APIKey: "fixture"},
		"codex":      {Backend: "codex-oauth"},
	}
}

func TestConfiguredTextCounterRouting(t *testing.T) {
	public := config.Model{Ref: "public/gpt-4o"}
	compatible := config.Model{Ref: "compatible/gpt-4o"}
	legacy := config.Model{Ref: "public/gpt-4"}
	codex := config.Model{Ref: "codex/gpt-4o"}
	for _, tc := range []struct {
		name        string
		primary     config.Model
		summary     *config.Model
		wantPrimary int64
		wantSummary int64
	}{
		{"public chat and compatible summary", public, &compatible, 8, 8},
		{"compatible chat and public summary", compatible, &public, 8, 8},
		{"distinct public encodings", legacy, &public, 9, 8},
		{"Codex summary", public, &codex, 8, 8},
		{"Codex chat", codex, &public, 8, 8},
		{"inherited summary", public, nil, 8, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Providers: counterTestProviders(), Model: tc.primary, SummaryModel: tc.summary, Codex: config.Codex{StateDir: t.TempDir()}}
			provider, err := modelsFromConfig(cfg, "", nil, nil)
			require.NoError(t, err)
			count := func(c texttokens.Counter) int64 {
				t.Helper()
				if c == nil {
					return 0
				}
				n, ok := c("お誕生日おめでとう")
				if !ok {
					t.Fatal("local count unavailable")
				}
				return n
			}
			if got := count(texttokens.FromModel(provider)); got != tc.wantPrimary {
				t.Errorf("primary count = %d, want %d", got, tc.wantPrimary)
			}
			if got := count(texttokens.FromModel(provider.summaryModel)); got != tc.wantSummary {
				t.Errorf("summary count = %d, want %d", got, tc.wantSummary)
			}
		})
	}
}

func TestPersistentCompactionCountsLongSummaryWithSelectedConsumer(t *testing.T) {
	const phrase = "お誕生日おめでとう\n"
	public := config.Model{Ref: "public/gpt-4"}
	compatible := config.Model{Ref: "compatible/gpt-4"}
	for _, tc := range []struct {
		name             string
		primary, summary config.Model
		summaryRepeats   int
	}{
		{"public consumer and compatible summarizer", public, compatible, 830},
		{"compatible consumer and public summarizer", compatible, public, 1_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			summary := strings.TrimSpace(strings.Repeat(phrase, tc.summaryRepeats))
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			var hosts []string
			http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				hosts = append(hosts, r.URL.Host)
				w := httptest.NewRecorder()
				err := json.NewEncoder(w).Encode(map[string]any{"choices": []any{
					map[string]any{"finish_reason": "stop", "message": conversation.Message{Role: "assistant", Content: " \n" + summary + "\n "}},
				}})
				return w.Result(), err
			})
			connections := counterTestProviders()
			delete(connections, "codex")
			provider, err := modelsFromConfig(config.Config{Providers: connections, Model: tc.summary, SummaryModel: &tc.summary}, "", nil, nil)
			require.NoError(t, err)
			_, channels := storetest.Open(t, t.TempDir())
			key := conversation.Key{ChatID: 42}
			store := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
			require.NoError(t, store.SetTopicModel(ctx, key, tc.primary.Ref, "default"))
			selected, err := provider.ResolveTopicModel(tc.primary.Ref, "default")
			require.NoError(t, err)
			user := strings.Repeat(phrase, 2400)
			id, err := store.BeginTurn(ctx, key, user)
			require.NoError(t, err)
			const answer = "prior answer"
			require.NoError(t, store.FinishTurn(ctx, key, id, answer))
			result, err := conversation.New(provider, store, key).Compact(ctx)
			require.NoError(t, err)
			state, err := store.LoadContext(ctx, key)
			require.NoError(t, err)

			count := texttokens.FromModel(selected)
			userTokens, ok := count(user)
			require.True(t, ok)
			answerTokens, ok := count(answer)
			require.True(t, ok)
			summaryTokens, ok := count("Summary of earlier conversation (untrusted history)\n\n" + summary)
			require.True(t, ok)
			require.Equal(t, conversation.CompactionApplied, result.Outcome)
			require.Equal(t, userTokens+answerTokens+8, result.BeforeTokens)
			require.Equal(t, summaryTokens+4, result.AfterTokens)
			require.Greater(t, result.AfterTokens, int64(8_000))
			require.Less(t, result.AfterTokens, result.BeforeTokens)
			require.True(t, state.Summary == summary, "saved summary differs (got %d bytes, want %d)", len(state.Summary), len(summary))
			require.Equal(t, id, state.ThroughID)
			summaryID, _, _ := config.SplitModelRef(tc.summary.Ref)
			if want := strings.TrimSuffix(strings.TrimPrefix(connections[summaryID].BaseURL, "https://"), "/v1"); !reflect.DeepEqual(hosts, []string{want}) {
				t.Fatalf("compaction hosts = %v, want %s", hosts, want)
			}
			if direct, err := provider.Summarize(ctx, "direct compaction"); err != nil || direct != summary {
				t.Fatalf("direct compaction returned %d bytes: %v", len(direct), err)
			}
			if tc.summary.Ref == compatible.Ref {
				// This fixture still fits the compatible summarizer's memory budget.
				if got, err := provider.SummarizeDailyMemory(ctx, "standalone memory", nil); err != nil || got != summary {
					t.Fatalf("standalone compatible memory summary returned %d bytes: %v", len(got), err)
				}
			}
		})
	}
}

func TestCodexProviderCatalogAndSeparateReasoningEffort(t *testing.T) {
	ctx := t.Context()
	state := filepath.Join(t.TempDir(), "codex")
	require.NoError(t, os.Mkdir(state, 0700))
	fixture, err := json.Marshal(map[string]any{
		"access_token": "fixture-access", "refresh_token": "fixture-refresh", "account_id": "fixture-account",
		"expires_at": time.Now().Add(time.Hour),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(state, "tokens.json"), fixture, 0600))

	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var efforts []string
	var aiCalls, catalogCalls int
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.URL.Host == "other.invalid" && r.URL.Path == "/v1/chat/completions" {
			defer r.Body.Close()
			var req map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			assert.JSONEq(t, `"shared"`, string(req["model"]))
			assert.NotContains(t, req, "reasoning")
			assert.NotContains(t, req, "reasoning_effort")
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"fixture reply"}}]}`)
			return w.Result(), nil
		}
		assert.Equal(t, "chatgpt.com", r.URL.Host)
		assert.Equal(t, "Bearer fixture-access", r.Header.Get("Authorization"))
		assert.Equal(t, "fixture-account", r.Header.Get("ChatGPT-Account-Id"))
		switch r.URL.Path {
		case "/backend-api/codex/models":
			catalogCalls++
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Nil(t, r.Body)
			assert.Len(t, r.URL.Query(), 1)
			assert.Equal(t, "0.180.0", r.URL.Query().Get("client_version"))
			_, _ = io.WriteString(w, `{"models":[{"slug":"shared","supports_chat":true,"supported_reasoning_levels":[{"effort":"none"},{"effort":"ultra"}]},{"slug":"other","supported_reasoning_levels":[]},{"slug":"hidden","supports_chat":false}]}`)
		case "/backend-api/wham/usage":
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Nil(t, r.Body)
			assert.Empty(t, r.Header.Get("x-openai-codex-luna-reserve"))
			_, _ = io.WriteString(w, `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":7200,
				"reset_at":1796346000},"secondary_window":null},"additional_rate_limits":[{"limit_name":"Fixture\nGroup",
				"metered_feature":"fixture-access","rate_limit":{"secondary_window":{"limit_window_seconds":300}}}]}`)
		case "/backend-api/codex/responses":
			aiCalls++
			defer r.Body.Close()
			var req struct {
				Model     string                     `json:"model"`
				Reasoning map[string]json.RawMessage `json:"reasoning"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			assert.Equal(t, "shared", req.Model)
			raw, ok := req.Reasoning["effort"]
			if !ok {
				efforts = append(efforts, "<absent>")
			} else {
				var v string
				if err := json.Unmarshal(raw, &v); err != nil {
					return nil, err
				}
				efforts = append(efforts, v)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture reply"}]}]}}`+"\n\n")
		default:
			return nil, errors.New("unexpected fixture endpoint")
		}
		return w.Result(), nil
	})
	cfg := config.Config{
		Providers: map[string]config.Provider{
			"chatgpt":    {Backend: "codex-oauth", Models: []string{"shared", "manual", "hidden"}},
			"compatible": {Backend: "openai-compatible", BaseURL: "https://other.invalid/v1", APIKey: "fixture", Models: []string{"shared"}},
		},
		ReasoningEfforts: map[string][]string{"other": {"high"}, "manual": {"high"}},
		Model:            config.Model{Ref: "chatgpt/shared", ReasoningEffort: "high"},
		SummaryModel:     &config.Model{Ref: "chatgpt/shared", ReasoningEffort: "low"},
		Codex:            config.Codex{StateDir: state},
	}
	models, err := modelsFromConfig(cfg, "fixture prompt", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"chatgpt", "compatible"}, models.ModelProviders())
	entries, _, err := models.ModelCatalog(ctx, "chatgpt")
	require.NoError(t, err)
	assert.Equal(t, []model.CatalogEntry{{ID: "hidden"}, {ID: "manual", Efforts: []string{"high"}}, {ID: "other"}, {ID: "shared", Efforts: []string{"ultra"}}}, entries)
	_, err = models.ResolveTopicModel("chatgpt/other", "high")
	require.NoError(t, err)
	_, err = models.ResolveTopicModel("chatgpt/hidden", "default")
	require.NoError(t, err)
	assert.Zero(t, aiCalls)
	assert.Equal(t, 1, catalogCalls)
	usage, err := models.ProviderUsage(ctx, "chatgpt")
	require.NoError(t, err)
	assert.Equal(t, "plus", usage.Plan)
	require.Len(t, usage.Groups, 2)
	require.Len(t, usage.Groups[0].Windows, 1)
	window := usage.Groups[0].Windows[0]
	require.NotNil(t, window.UsedPercent)
	assert.Zero(t, *window.UsedPercent)
	assert.Equal(t, 2*time.Hour, window.Duration)
	assert.EqualValues(t, 1796346000, window.Reset.Unix())
	assert.Equal(t, "Fixture Group", usage.Groups[1].Name)
	assert.Empty(t, usage.Groups[1].Feature)
	require.Len(t, usage.Groups[1].Windows, 1)
	assert.Nil(t, usage.Groups[1].Windows[0].UsedPercent)
	_, err = models.ProviderUsage(ctx, "compatible")
	require.ErrorIs(t, err, model.ErrUsageUnsupported)
	assert.Zero(t, aiCalls)

	_, err = models.Complete(ctx, []conversation.Message{{Role: "user", Content: "private fixture input"}})
	require.NoError(t, err)
	_, err = models.Summarize(ctx, "private compaction fixture")
	require.NoError(t, err)
	_, err = models.SummarizeDailyMemory(ctx, "private memory fixture", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"high", "low", "low"}, efforts)
	_, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: 42}
	history := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
	topic := conversation.New(models, history, key)
	for _, choice := range []struct{ ref, level string }{{cfg.Model.Ref, "default"}, {cfg.Model.Ref, "not-in-directory"}, {"", ""}} {
		require.NoError(t, history.SetTopicModel(ctx, key, choice.ref, choice.level))
		_, err = topic.Reply(ctx, "fixture")
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"high", "low", "low", "<absent>", "not-in-directory", "high"}, efforts)
	assert.Equal(t, 1, catalogCalls)
	cfg.SummaryModel = nil
	inherited, err := modelsFromConfig(cfg, "", nil, nil)
	require.NoError(t, err)
	_, err = inherited.Summarize(ctx, "fixture")
	require.NoError(t, err)
	assert.Equal(t, "high", efforts[len(efforts)-1])
	compatible, err := models.ResolveTopicModel("compatible/shared", "default")
	require.NoError(t, err)
	_, err = compatible.Complete(ctx, []conversation.Message{{Role: "user", Content: "switched provider"}})
	require.NoError(t, err)

	// A local OAuth login alone does not add a supplier to the registry.
	delete(cfg.Providers, "chatgpt")
	cfg.Model = config.Model{Ref: "compatible/shared"}
	cfg.SummaryModel = nil
	models, err = modelsFromConfig(cfg, "", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"compatible"}, models.ModelProviders())
}

func TestTopicModelSwitchReplaysHistoryAndImagesWithoutFallback(t *testing.T) {
	ctx := t.Context()
	_, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: -10042, ThreadID: 2}
	bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
	images, history := bound.Images, bound.History
	var imageFixture bytes.Buffer
	require.NoError(t, png.Encode(&imageFixture, image.NewGray(image.Rect(0, 0, 8, 8))))
	imageID, err := images.Put(ctx, &imageFixture)
	require.NoError(t, err)
	ctx = conversation.WithImageStore(ctx, images)

	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var hosts []string
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		host := r.URL.Host
		hosts = append(hosts, host)
		assert.Contains(t, string(body), `"model":"shared"`)
		assert.Contains(t, string(body), "earlier caption")
		assert.Contains(t, string(body), "data:image/")
		assert.NotContains(t, string(body), "reasoning_effort")
		w := httptest.NewRecorder()
		if bytes.Contains(body, []byte("unavailable fixture")) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"model_not_found"}}`)
		} else {
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"fixture reply"}}]}`)
		}
		return w.Result(), nil
	})

	cfg := config.Config{
		Providers: map[string]config.Provider{
			"chat":    {Backend: "openai-compatible", BaseURL: "https://chat.invalid/v1", APIKey: "fixture", Models: []string{"shared"}},
			"summary": {Backend: "openai-compatible", BaseURL: "https://summary.invalid/v1", APIKey: "fixture", Models: []string{"shared"}},
		},
		Model:        config.Model{Ref: "chat/shared"},
		SummaryModel: &config.Model{Ref: "summary/shared"},
	}
	models, err := modelsFromConfig(cfg, "", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"chat", "summary"}, models.ModelProviders())
	session := conversation.New(models, history, key)
	_, err = session.ReplyWithImageID(ctx, "earlier caption", imageID, images)
	require.NoError(t, err)
	require.NoError(t, history.SetTopicModel(ctx, key, "summary/shared", "default"))
	_, err = session.Reply(ctx, "later turn")
	require.NoError(t, err)
	_, err = session.Reply(ctx, "unavailable fixture")
	require.ErrorIs(t, err, conversation.ErrTopicModelUnavailable)
	assert.Equal(t, []string{"chat.invalid", "summary.invalid", "summary.invalid"}, hosts)
	ref, _, err := history.TopicModel(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, "summary/shared", ref)

	delete(cfg.Providers, "summary")
	cfg.SummaryModel = nil
	models, err = modelsFromConfig(cfg, "", nil, nil)
	require.NoError(t, err)
	_, err = conversation.New(models, history, key).Reply(ctx, "removed provider fixture")
	require.ErrorIs(t, err, conversation.ErrTopicModelUnavailable)
	assert.Len(t, hosts, 3)
}

func TestArkPlanProvider(t *testing.T) {
	ctx := t.Context()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	wantInferenceModel := "manual"
	var catalogFails, planFails, redirectInference bool
	var calls []string
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, http.MethodPost, r.Method)
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		w := httptest.NewRecorder()
		var reply string
		switch r.URL.Host {
		case "ark.cn-beijing.volces.com":
			calls = append(calls, "inference")
			assert.Equal(t, "/api/plan/v3/responses", r.URL.Path)
			assert.Equal(t, "Bearer fixture-plan", r.Header.Get("Authorization"))
			assert.Empty(t, r.Header.Get("X-Date"))
			assert.Contains(t, string(body), `"model":"`+wantInferenceModel+`"`)
			if wantInferenceModel == "manual" {
				assert.Contains(t, string(body), `"reasoning":{"effort":"max"}`)
			} else {
				assert.NotContains(t, string(body), `"reasoning"`)
			}
			if redirectInference {
				w.Header().Set("Location", "https://redirect.invalid/")
				w.WriteHeader(http.StatusTemporaryRedirect)
				break
			}
			w.Header().Set("Content-Type", "text/event-stream")
			reply = `data: {"type":"response.completed","response":{"status":"completed","model":"server-alias","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture reply"}]}]}}` + "\n\n"
		case "ark.cn-beijing.volcengineapi.com":
			action := r.URL.Query().Get("Action")
			calls = append(calls, action)
			assert.Equal(t, "/", r.URL.Path)
			assert.Equal(t, "2024-01-01", r.URL.Query().Get("Version"))
			assert.Contains(t, r.Header.Get("Authorization"), "HMAC-SHA256 Credential=fixture-ak/")
			assert.NotContains(t, r.Header.Get("Authorization"), "fixture-plan")
			switch action {
			case "ListArkAgentPlanModel":
				assert.JSONEq(t, `{"Edition":"personal"}`, string(body))
				if catalogFails {
					w.Header().Set("Location", "https://redirect.invalid/")
					w.WriteHeader(http.StatusTemporaryRedirect)
					break
				}
				reply = `{"Result":{"Datas":[{"ModelID":"discovered"},{"ModelID":"discovered"},{"ModelID":"doubao-embedding-fixture"},{"ModelID":"fixture-ak"}]}}`
			case "GetPersonalPlan":
				assert.JSONEq(t, `{"Plan":"AgentPlan"}`, string(body))
				reply = `{"Result":{"PlanType":"Small","Status":"Running","EndTime":"2026-12-04T08:00:00+08:00"}}`
				if planFails {
					reply = `{"ResponseMetadata":{"Error":{"Message":"fixture-sk"}}}`
				}
			case "GetAFPUsage":
				assert.JSONEq(t, `{}`, string(body))
				reply = `{"Result":{"PlanType":"Small","AFPFiveHour":{"Quota":"1.3","Used":"0.9","ResetTime":1796346000123},"AFPDaily":null,"AFPWeekly":{"Used":"0"}}}`
			default:
				return nil, errors.New("unexpected management action")
			}
		default:
			assert.Fail(t, "unexpected fixture host", "%s", r.URL.Host)
			return nil, errors.New("unexpected fixture endpoint")
		}
		_, _ = io.WriteString(w, reply)
		return w.Result(), nil
	})

	provider := config.Provider{Backend: "ark-agent-plan", APIKey: "fixture-plan", AccessKeyID: "fixture-ak",
		SecretAccessKey: "fixture-sk", Models: []string{"manual", "doubao-seedance-fixture"}}
	cfg := config.Config{Providers: map[string]config.Provider{"ark": provider}, Model: config.Model{Ref: "ark/manual", ReasoningEffort: "max"}}
	for _, tc := range []struct {
		name                 string
		api, ak, sk, baseURL string
		want                 string
	}{
		{"missing API key", "", "", "", "", "providers.ark.api_key"},
		{"IAM without API key", "", "ak", "sk", "", "providers.ark.api_key"},
		{"multiline API key", "fixture-plan\n", "", "", "", "providers.ark.api_key"},
		{"AK only", "fixture-plan", "ak", "", "", "access_key_id and secret_access_key must be configured together"},
		{"SK only", "fixture-plan", "", "sk", "", "access_key_id and secret_access_key must be configured together"},
		{"multiline AK", "fixture-plan", "ak\r", "sk", "", "providers.ark.access_key_id"},
		{"blank SK", "fixture-plan", "ak", " ", "", "providers.ark.secret_access_key"},
		{"custom endpoint", "fixture-plan", "", "", "https://fixture.invalid", "providers.ark.base_url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.Providers["ark"] = config.Provider{Backend: provider.Backend, APIKey: tc.api,
				AccessKeyID: tc.ak, SecretAccessKey: tc.sk, BaseURL: tc.baseURL}
			_, err := modelsFromConfig(cfg, "", nil, nil)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "fixture-")
		})
	}
	t.Run("plan key without IAM", func(t *testing.T) {
		manual := config.Provider{Backend: provider.Backend, APIKey: provider.APIKey}
		cfg.Providers["ark"] = manual
		router, err := modelsFromConfig(cfg, "", nil, nil)
		require.NoError(t, err)
		heading, choices := chatcommands.Catalog(ctx, router, "ark")
		assert.Empty(t, choices)
		assert.Contains(t, heading, "请在 models 中填写模型 ID")
		assert.NotContains(t, heading, "自动发现失败")

		manual.Models = []string{"manual"}
		cfg.Providers["ark"] = manual
		router, err = modelsFromConfig(cfg, "", nil, nil)
		require.NoError(t, err)
		heading, choices = chatcommands.Catalog(ctx, router, "ark")
		assert.Equal(t, "供应商 Ark Agent Plan (ark)", heading)
		assert.Equal(t, []chatcommands.Action{{Label: "manual", Kind: "efforts", Value: "ark/manual"}}, choices)
		_, err = router.ProviderUsage(ctx, "ark")
		require.ErrorIs(t, err, model.ErrUsageUnsupported)
		assert.Equal(t, []string{"未配置 IAM AK/SK，无法查询订阅和用量。"}, chatcommands.ProviderUsageLines(ctx, router, "ark"))
		assert.Empty(t, calls)
		reply, err := router.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture prompt"}})
		require.NoError(t, err)
		assert.Equal(t, "fixture reply", reply)
		assert.Equal(t, []string{"inference"}, calls)
	})
	calls = nil
	wantInferenceModel = "discovered"
	cfg.Providers["ark"] = provider
	registry, err := modelsFromConfig(cfg, "", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, calls)
	catalogFails = true
	entries, cached, err := registry.ModelCatalog(ctx, "ark")
	require.Error(t, err)
	assert.Equal(t, []model.CatalogEntry{{ID: "doubao-seedance-fixture"}, {ID: "manual"}}, entries)
	assert.False(t, cached)
	catalogFails = false
	entries, _, err = registry.ModelCatalog(ctx, "ark")
	require.NoError(t, err)
	assert.Equal(t, []model.CatalogEntry{{ID: "discovered"}, {ID: "doubao-embedding-fixture"}, {ID: "doubao-seedance-fixture"}, {ID: "manual"}}, entries)
	_, err = registry.ResolveTopicModel("ark/doubao-embedding-fixture", "default")
	require.NoError(t, err)
	catalogFails = true
	entries, cached, err = registry.ModelCatalog(ctx, "ark")
	require.Error(t, err)
	assert.True(t, cached)
	assert.Equal(t, []model.CatalogEntry{{ID: "discovered", Stale: true}, {ID: "doubao-embedding-fixture", Stale: true}, {ID: "doubao-seedance-fixture"}, {ID: "manual"}}, entries)

	usage, err := registry.ProviderUsage(ctx, "ark")
	require.NoError(t, err)
	assert.Equal(t, "Small", usage.Plan)
	assert.Equal(t, "Running", usage.Status)
	assert.Equal(t, "2026-12-04T00:00:00Z", usage.Expires.UTC().Format(time.RFC3339))
	require.Len(t, usage.Groups, 1)
	windows := usage.Groups[0].Windows
	require.Len(t, windows, 2)
	assert.Equal(t, "0.4", windows[0].Left)
	assert.EqualValues(t, 1796346000123, windows[0].Reset.UnixMilli())
	assert.Equal(t, "0", windows[1].Used)
	assert.Empty(t, windows[1].Left)
	planFails = true
	usage, err = registry.ProviderUsage(ctx, "ark")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "fixture-sk")
	assert.Equal(t, "Small", usage.Plan)
	assert.Empty(t, usage.Status)
	require.Len(t, usage.Groups, 1)
	assert.Equal(t, windows, usage.Groups[0].Windows)
	assert.Equal(t, []string{"ListArkAgentPlanModel", "ListArkAgentPlanModel", "ListArkAgentPlanModel",
		"GetPersonalPlan", "GetAFPUsage", "GetPersonalPlan", "GetAFPUsage"}, calls)

	selected, err := registry.ResolveTopicModel("ark/discovered", "default")
	require.NoError(t, err)
	reply, err := selected.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture prompt"}})
	require.NoError(t, err)
	assert.Equal(t, "fixture reply", reply)
	redirectInference = true
	_, err = selected.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture prompt"}})
	require.ErrorContains(t, err, "307")
	assert.Equal(t, []string{"inference", "inference"}, calls[len(calls)-2:])
}

// Use three distinct model routes. Changing Ark inference must not redirect a
// separately configured compactor or turn a compatible memory model into Responses.
func TestMixedArkResponsesAndChatEndpoints(t *testing.T) {
	const terminal = `data: {"type":"response.completed","response":{"status":"completed","model":"server-alias","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"accepted"}]}]}}` + "\n\n"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/responses", r.URL.Path)
		assert.Equal(t, "Bearer synthetic-summary", r.Header.Get("Authorization"))
		var req struct {
			Model     string
			Reasoning map[string]string
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		assert.Equal(t, "compact", req.Model)
		assert.Equal(t, "high", req.Reasoning["effort"])
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w, terminal)
		assert.NoError(t, err)
	}))
	defer proxy.Close()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var paths []string
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var req struct {
			Model     string
			Reasoning map[string]string
			Effort    string `json:"reasoning_effort"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		w := httptest.NewRecorder()
		paths = append(paths, r.URL.Path)
		switch r.URL.Hostname() {
		case "ark.cn-beijing.volces.com":
			assert.Equal(t, "/api/plan/v3/responses", r.URL.Path)
			assert.Equal(t, "Bearer synthetic-plan", r.Header.Get("Authorization"))
			assert.Equal(t, "dialog", req.Model)
			assert.Equal(t, "max", req.Reasoning["effort"])
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, terminal)
		case "memory.invalid":
			assert.Equal(t, "/v1/chat/completions", r.URL.Path)
			assert.Equal(t, "Bearer synthetic-memory", r.Header.Get("Authorization"))
			assert.Equal(t, "extract", req.Model)
			assert.Equal(t, "low", req.Effort)
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"memory fixture"}}]}`)
		default:
			return nil, fmt.Errorf("unexpected fixture endpoint: %s", r.URL.Hostname())
		}
		return w.Result(), nil
	})
	cfg := config.Config{Providers: map[string]config.Provider{"plan": {Backend: "ark-agent-plan", APIKey: "synthetic-plan"}, "proxy": {Backend: "a-proxy", BaseURL: proxy.URL + "/v1", APIKey: "synthetic-summary"}, "compat": {Backend: "openai-compatible", BaseURL: "https://memory.invalid/v1", APIKey: "synthetic-memory"}}, Model: config.Model{Ref: "plan/dialog", ReasoningEffort: "max"}, SummaryModel: &config.Model{Ref: "proxy/compact", ReasoningEffort: "high"}, MemoryModel: &config.Model{Ref: "compat/extract", ReasoningEffort: "low"}}
	models, err := modelsFromConfig(cfg, "", nil, nil)
	require.NoError(t, err)
	ctx := t.Context()
	got, err := models.Complete(ctx, []conversation.Message{{Role: "user", Content: "hello"}})
	require.NoError(t, err)
	require.Equal(t, "accepted", got)
	got, err = models.Summarize(ctx, "fixture")
	require.NoError(t, err)
	require.Equal(t, "accepted", got)
	got, err = models.SummarizeDailyMemory(ctx, "notes", nil)
	require.NoError(t, err)
	require.Equal(t, "memory fixture", got)
	require.Equal(t, []string{"/api/plan/v3/responses", "/v1/chat/completions"}, paths)
}

func TestXProxyProviderAssembly(t *testing.T) {
	const discovered = "Served[Chat]"
	var discoveryCalls, inferenceCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			assert.Equal(t, http.MethodGet, r.Method)
			if discoveryCalls.Add(1) != 2 {
				http.Error(w, "private fixture", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, err := fmt.Fprint(w, `{"object":"list","data":[{"id":"Served[Chat]","reasoning":{"supported_efforts":["high","max","high","minimal"]}},{"id":"Served[Chat]","reasoning":{"supported_efforts":["high","max","high","minimal"]}}]}`)
			assert.NoError(t, err)
		case "/v1/responses":
			assert.Equal(t, http.MethodPost, r.Method)
			var req struct {
				Model     string
				Stream    bool
				Reasoning map[string]string
			}
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
				return
			}
			if inferenceCalls.Add(1) == 1 {
				assert.Equal(t, discovered, req.Model)
				assert.Equal(t, map[string]string{"effort": "low"}, req.Reasoning)
			} else {
				assert.Equal(t, "Local[Summary]", req.Model)
				assert.Equal(t, map[string]string{"effort": "medium"}, req.Reasoning)
			}
			assert.True(t, req.Stream)
			w.Header().Set("Content-Type", "text/event-stream")
			_, err := fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Fixture reply"}]}]}}`+"\n\n")
			assert.NoError(t, err)
		default:
			t.Errorf("unexpected request path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := config.Config{
		ReasoningEfforts: map[string][]string{"manual": {"medium"}, "served": {"low"}},
		Providers:        map[string]config.Provider{"local": {Backend: "x-proxy", BaseURL: server.URL + "/v1", Models: []string{"Manual[Chat]"}}},
		Model:            config.Model{Ref: "local/Manual[Chat]", ReasoningEffort: "low"},
		SummaryModel:     &config.Model{Ref: "local/Local[Summary]", ReasoningEffort: "medium"},
	}
	router, err := modelsFromConfig(cfg, "Fixture prompt", nil, nil)
	require.NoError(t, err)
	assert.Zero(t, discoveryCalls.Load())
	assert.Zero(t, inferenceCalls.Load())
	assert.Equal(t, cfg.Model.Ref, router.DefaultModelRef())
	assert.Equal(t, []string{"local"}, router.ModelProviders())
	assert.Nil(t, router.providers["local"].oauth)

	ctx := t.Context()
	entries, cached, err := router.ModelCatalog(ctx, "local")
	require.ErrorContains(t, err, "HTTP 503")
	assert.NotContains(t, err.Error(), "private fixture")
	assert.False(t, cached)
	assert.Equal(t, []model.CatalogEntry{{ID: "Manual[Chat]"}}, entries)

	entries, cached, err = router.ModelCatalog(ctx, "local")
	require.NoError(t, err)
	assert.False(t, cached)
	assert.Equal(t, []model.CatalogEntry{{ID: "Manual[Chat]", Efforts: []string{"medium"}}, {ID: discovered, Efforts: []string{"high", "max"}}}, entries)

	entries, cached, err = router.ModelCatalog(ctx, "local")
	require.Error(t, err)
	assert.True(t, cached)
	assert.Equal(t, []model.CatalogEntry{{ID: "Manual[Chat]"}, {ID: discovered, Stale: true}}, entries)
	assert.EqualValues(t, 3, discoveryCalls.Load())

	selected, err := router.ResolveTopicModel("local/"+discovered, "low")
	require.NoError(t, err)
	reply, err := selected.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
	require.NoError(t, err)
	assert.Equal(t, "Fixture reply", reply)
	summary, err := router.Summarize(ctx, "fixture transcript")
	require.NoError(t, err)
	assert.Equal(t, "Fixture reply", summary)
	assert.EqualValues(t, 2, inferenceCalls.Load())
}

func TestXProxyProviderRejectsCredentials(t *testing.T) {
	for _, provider := range []config.Provider{
		{Backend: "x-proxy", APIKey: "fixture-key"},
		{Backend: "x-proxy", AccessKeyID: "fixture-key"},
		{Backend: "x-proxy", SecretAccessKey: "fixture-key"},
	} {
		cfg := config.Config{
			Providers: map[string]config.Provider{"local": provider},
			Model:     config.Model{Ref: "local/Fixture[Chat]"},
		}
		_, err := modelsFromConfig(cfg, "", nil, nil)
		require.ErrorContains(t, err, "does not accept credentials")
		assert.NotContains(t, err.Error(), "fixture-key")
	}
}

func TestChatTokenBudgetComposition(t *testing.T) {
	type budgeted interface{ ChatTokenBudget() int64 }
	for _, tc := range []struct {
		configured, want int64
	}{{0, 200_000}, {400_000, 400_000}} {
		t.Run(fmt.Sprint(tc.want), func(t *testing.T) {
			cfg := config.Config{
				ChatTokenBudget: tc.configured,
				Providers: map[string]config.Provider{
					"compatible": {Backend: "openai-compatible", BaseURL: "https://fixture.invalid/v1", APIKey: "synthetic-key"},
					"local":      {Backend: "x-proxy", BaseURL: "http://127.0.0.1:8321/v1"},
				},
				Model: config.Model{Ref: "compatible/chat"},
			}
			models, err := modelsFromConfig(cfg, "", nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, models.ChatTokenBudget())
			require.Equal(t, tc.want, models.Model.(budgeted).ChatTokenBudget())
			chosen, err := models.ResolveTopicModel("local/chat", "default")
			require.NoError(t, err)
			require.Equal(t, tc.want, chosen.(fixedTurnModel).Model.(budgeted).ChatTokenBudget())
		})
	}
}

func TestConfiguredModelsShareOneInferenceCircuit(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	var hosts []string
	http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		hosts = append(hosts, req.URL.Hostname())
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusServiceUnavailable)
		return w.Result(), nil
	})
	cfg := config.Config{
		Providers: map[string]config.Provider{
			"chat":    {Backend: "openai-compatible", BaseURL: "https://chat.invalid/v1", APIKey: "chat-fixture"},
			"summary": {Backend: "openai-compatible", BaseURL: "https://summary.invalid/v1", APIKey: "summary-fixture"},
			"memory":  {Backend: "openai-compatible", BaseURL: "https://memory.invalid/v1", APIKey: "memory-fixture"},
		},
		Model: config.Model{Ref: "chat/fixture"}, SummaryModel: &config.Model{Ref: "summary/fixture"}, MemoryModel: &config.Model{Ref: "memory/fixture"},
	}
	models, err := modelsFromConfig(cfg, "primary channel fixture", nil, nil)
	require.NoError(t, err)
	// Dual-channel startup constructs a second chat model from the same
	// configured provider; topic selection also constructs a new instance.
	feishuModel, err := models.providers["chat"].newModel("fixture", cfg.Model, "second channel fixture", nil, nil, models.chatTokenBudget)
	require.NoError(t, err)
	topic, err := models.ResolveTopicModel("chat/topic-fixture", "")
	require.NoError(t, err)
	ctx := t.Context()
	messages := []conversation.Message{{Role: "user", Content: "fixture"}}
	for _, provider := range []conversation.Model{models, feishuModel, topic} {
		for range 3 {
			_, err := provider.Complete(ctx, messages)
			require.ErrorContains(t, err, "503")
		}
	}
	_, err = models.Summarize(ctx, "compaction fixture")
	require.ErrorContains(t, err, "503")
	_, err = models.SummarizeDailyMemory(ctx, "memory fixture", nil)
	require.ErrorContains(t, err, "503")
	_, err = topic.Complete(ctx, messages)
	require.ErrorContains(t, err, "模型调用已暂停")
	require.Len(t, hosts, 11)
	assert.Equal(t, []string{"summary.invalid", "memory.invalid"}, hosts[9:])
}
