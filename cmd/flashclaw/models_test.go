package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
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
			if len(req.Tools) != 0 || r.Header.Get("Authorization") != "Bearer summary-key" || req.Messages[0].Content == "chat system prompt" {
				t.Fatalf("summary request was not isolated: %+v", req)
			}
		} else if req.Messages[0].Content != "chat system prompt" || r.Header.Get("Authorization") != "Bearer chat-key" || len(req.Tools) == 0 {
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
