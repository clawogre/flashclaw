package model

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestOpenAIRequest(t *testing.T) {
	svc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v3/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("wrong method, path, or auth")
			w.WriteHeader(400)
			return
		}
		var input struct {
			Model    string
			Messages []conversation.Message
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Model != "test-model" || len(input.Messages) != 1 || input.Messages[0] != (conversation.Message{Role: "user", Content: "ping"}) {
			t.Errorf("wrong request: %+v, %v", input, err)
			w.WriteHeader(400)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"pong"}}]}`)
	}))
	defer svc.Close()
	client, err := NewOpenAI(svc.URL+"/api/v3/", "test-model", "test-key", svc.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "ping"}})
	if got != "pong" || err != nil {
		t.Fatalf("reply=%q, err=%v", got, err)
	}
}

func TestOpenAIRejectsRedirectAndOmitsBodyFromErrors(t *testing.T) {
	var redirected atomic.Bool
	svc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat/completions":
			http.Redirect(w, r, "/credential-sink", http.StatusTemporaryRedirect)
			fmt.Fprint(w, "private-response-marker")
		default:
			redirected.Store(true)
		}
	}))
	defer svc.Close()
	client, err := NewOpenAI(svc.URL, "test-model", "test-key", svc.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Complete(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "307") || strings.Contains(err.Error(), "private-response-marker") || redirected.Load() {
		t.Fatalf("unsafe redirect handling: %v", err)
	}
}
