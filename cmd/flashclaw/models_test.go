package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/texttokens"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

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
	cfg := config.Config{Model: config.Model{Name: "chat-model", BaseURL: "https://chat.invalid/v1", APIKey: "chat-key"}, SummaryModel: &config.Model{Name: "summary-model", BaseURL: "https://summary.invalid/v1", APIKey: "summary-key"}}
	p, err := modelsFromConfig(cfg, "chat system prompt", tools.New(t.TempDir()), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "chat"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Summarize(ctx, "compact"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SummarizeMemory(ctx, "week", "memory"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Summarize(ctx, "fail"); err == nil {
		t.Fatal("failed summary was accepted")
	}
	want := []string{"chat.invalid:chat-model:chat", "summary.invalid:summary-model:compact", "summary.invalid:summary-model:memory", "summary.invalid:summary-model:fail"}
	if !reflect.DeepEqual(sequence, want) {
		t.Fatalf("requests: %v", sequence)
	}
}

func TestConfiguredImageSummariesUseSelectedEndpoint(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, filepath.Join(dir, "db", "history.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	images := vision.NewStore(dir, store)
	var fixture bytes.Buffer
	if err := png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	id, err := images.Put(ctx, &fixture)
	if err != nil {
		t.Fatal(err)
	}
	ctx = conversation.WithImageStore(ctx, images)
	var hosts []string
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		hosts = append(hosts, r.URL.Hostname())
		w := httptest.NewRecorder()
		if _, err := io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
		return w.Result(), nil
	})
	const yamlConfig = `
model:
  name: chat-unknown
  base_url: https://chat.invalid/v1
  api_key: fixture
  image_tokens_per_image: 100
summary_model:
  name: summary-unknown
  base_url: https://summary.invalid/v1
  api_key: fixture
  image_tokens_per_image: 190000
`
	path := filepath.Join(dir, "fixture.yaml")
	if err := os.WriteFile(path, []byte(yamlConfig), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	providers, err := modelsFromConfig(cfg, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	messages := []conversation.Message{{Role: "user", ImageIDs: []string{id}}}
	if _, err := providers.Complete(ctx, messages); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.SummarizeWithImages(ctx, "Compact", []string{id}); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.SummarizeDailyMemoryWithImages(ctx, "Daily", []string{id}); err != nil {
		t.Fatalf("daily summary did not bypass image accounting: %v", err)
	}
	cfg.SummaryModel = nil
	providers, err = modelsFromConfig(cfg, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := providers.SummarizeDailyMemoryWithImages(ctx, "Daily", []string{id}); err != nil {
		t.Fatalf("daily summary did not use the primary endpoint: %v", err)
	}
	if want := []string{"chat.invalid", "summary.invalid", "summary.invalid", "chat.invalid"}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("unexpected outbound hosts: %v", hosts)
	}
}

func TestConfiguredTextCounterRouting(t *testing.T) {
	public := config.Model{Name: "gpt-4o", BaseURL: "https://api.openai.com/v1", APIKey: "fixture"}
	compatible := config.Model{Name: public.Name, BaseURL: "https://summary.invalid/v1", APIKey: "fixture"}
	legacy := config.Model{Name: "gpt-4", BaseURL: public.BaseURL, APIKey: "fixture"}
	codex := config.Model{Backend: "codex-oauth", Name: public.Name}
	for _, tc := range []struct {
		name        string
		primary     config.Model
		summary     *config.Model
		wantPrimary int64
		wantSummary int64
	}{
		{"public chat and compatible summary", public, &compatible, 8, 0},
		{"compatible chat and public summary", compatible, &public, 0, 8},
		{"distinct public encodings", legacy, &public, 9, 8},
		{"Codex summary", public, &codex, 8, 0},
		{"Codex chat", codex, &public, 0, 8},
		{"inherited summary", public, nil, 8, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Model: tc.primary, SummaryModel: tc.summary, Codex: config.Codex{StateDir: t.TempDir()}}
			provider, err := modelsFromConfig(cfg, "", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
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

func TestPersistentCompactionUsesConsumerBudget(t *testing.T) {
	const phrase = "中华人民共和国 OpenAI\n"
	summary := strings.TrimSpace(strings.Repeat(phrase, 1500))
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
	public := config.Model{Name: "gpt-4o", BaseURL: "https://api.openai.com/v1", APIKey: "fixture"}
	compatible := config.Model{Name: "gpt-4o", BaseURL: "https://summary.invalid/v1", APIKey: "fixture"}
	for _, tc := range []struct {
		name             string
		primary, summary config.Model
		applied          bool
	}{
		{"public consumer and compatible summarizer", public, compatible, true},
		{"compatible consumer and public summarizer", compatible, public, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			hosts = nil
			provider, err := modelsFromConfig(config.Config{Model: tc.primary, SummaryModel: &tc.summary}, "", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "db", "history.sqlite3"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			key := conversation.Key{ChatID: 42}
			user := strings.Repeat(phrase, 2400)
			id, err := store.BeginTurn(ctx, key, user)
			if err != nil {
				t.Fatal(err)
			}
			const answer = "prior answer"
			if err := store.FinishTurn(ctx, key, id, answer); err != nil {
				t.Fatal(err)
			}
			result, err := conversation.New(provider, store, key).Compact(ctx)
			state, loadErr := store.LoadContext(ctx, key)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if tc.applied {
				count := provider.TextCounter()
				userTokens, _ := count(user)
				answerTokens, _ := count(answer)
				summaryTokens, _ := count("Summary of earlier conversation (untrusted history)\n\n" + summary)
				if err != nil || result.Outcome != conversation.CompactionApplied ||
					result.BeforeTokens != userTokens+answerTokens+8 || result.AfterTokens != summaryTokens+4 ||
					state.Summary != summary || state.ThroughID != id {
					t.Fatalf("compaction result = %+v, saved bytes = %d, through = %d: %v", result, len(state.Summary), state.ThroughID, err)
				}
			} else if !errors.Is(err, conversation.ErrCompaction) || state.ThroughID != 0 || state.Summary != "" {
				t.Fatalf("compaction exceeded the consumer budget: result = %+v, through = %d: %v", result, state.ThroughID, err)
			}
			if want := strings.TrimSuffix(strings.TrimPrefix(tc.summary.BaseURL, "https://"), "/v1"); !reflect.DeepEqual(hosts, []string{want}) {
				t.Fatalf("compaction hosts = %v, want %s", hosts, want)
			}
			if !tc.applied {
				if direct, err := provider.Summarize(ctx, "direct compaction"); err != nil || direct != summary {
					t.Fatalf("direct compaction returned %d bytes: %v", len(direct), err)
				}
				if _, err := provider.SummarizeMemory(ctx, "day", "standalone memory"); err == nil {
					t.Fatal("standalone memory summary exceeded its existing budget")
				}
			}
		})
	}
}
