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

func TestConfiguredImageFallbackIsEndpointSpecific(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, filepath.Join(dir, "history.sqlite3"))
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
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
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
	if _, err := providers.SummarizeDailyMemoryWithImages(ctx, "Daily", []string{id}); !errors.Is(err, conversation.ErrCompactionInputTooLarge) {
		t.Fatalf("summary endpoint did not use its own fallback: %v", err)
	}
	cfg.SummaryModel = nil
	providers, err = modelsFromConfig(cfg, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := providers.SummarizeDailyMemoryWithImages(ctx, "Daily", []string{id}); err != nil {
		t.Fatalf("summary did not inherit the primary fallback: %v", err)
	}
	if want := []string{"chat.invalid", "summary.invalid", "chat.invalid"}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("unexpected outbound hosts: %v", hosts)
	}
}
