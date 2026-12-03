package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

const testPrompt = "Workspace test system prompt.\n\n- Keep formatting."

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
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Model != "test-model" || len(input.Messages) != 2 || !reflect.DeepEqual(input.Messages[0], conversation.Message{Role: "system", Content: testPrompt}) || !reflect.DeepEqual(input.Messages[1], conversation.Message{Role: "user", Content: "ping"}) {
			t.Errorf("wrong request: %+v, %v", input, err)
			w.WriteHeader(400)
			return
		}
		if _, err := fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"pong"}}]}`); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	}))
	defer svc.Close()
	client, err := NewOpenAI(svc.URL+"/api/v3/", "test-model", "test-key", testPrompt, svc.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "ping"}})
	if got != "pong" || err != nil {
		t.Fatalf("reply=%q, err=%v", got, err)
	}
}

func TestOpenAIRejectsRedirectAndRetainsBody(t *testing.T) {
	var redirected atomic.Bool
	transport := summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/chat/completions":
			w.Header().Set("Location", "/credential-sink")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = fmt.Fprint(w, "synthetic response marker")
		default:
			redirected.Store(true)
		}
		return w.Result(), nil
	})
	client, err := NewOpenAI("https://model.invalid", "test-model", "test-key", testPrompt, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Complete(t.Context(), nil)
	if err == nil || err.Error() != "model HTTP status 307: synthetic response marker" || redirected.Load() {
		t.Fatalf("unsafe redirect handling: %v", err)
	}
}

func TestOpenAIResponseFailures(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"unauthorized", 401, "private-response-marker", "model HTTP status 401: private-response-marker"},
		{"rate-limited", 429, "private-response-marker", "model HTTP status 429: private-response-marker"},
		{"upstream-error", 503, "private-response-marker", "model HTTP status 503: private-response-marker"},
		{"invalid-json", 200, "private-response-marker", "invalid model response"},
		{"empty-choices", 200, `{"choices":[]}`, "model returned no text"},
		{"empty-content", 200, `{"choices":[{"message":{"content":" "}}]}`, "model returned no text"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				w := httptest.NewRecorder()
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprint(w, tt.body)
				return w.Result(), nil
			})
			client, err := NewOpenAI("https://model.invalid", "test-model", "test-key", testPrompt, &http.Client{Transport: transport})
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.Complete(t.Context(), nil)
			if got != "" || err == nil || err.Error() != tt.want {
				t.Fatalf("reply=%q error=%v", got, err)
			}
		})
	}
}

func TestOpenAICanceledContext(t *testing.T) {
	var entered atomic.Bool
	svc := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { entered.Store(true) }))
	defer svc.Close()
	client, err := NewOpenAI(svc.URL, "test-model", "test-key", testPrompt, svc.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.Complete(ctx, nil); !errors.Is(err, context.Canceled) || entered.Load() {
		t.Fatalf("canceled request: err=%v reached server=%v", err, entered.Load())
	}
}
