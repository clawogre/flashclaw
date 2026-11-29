package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestCompleteReplaysTextHistoryWithoutTools(t *testing.T) {
	const prompt = "Workspace test instructions.\n\n- Keep formatting."
	access := mockAccess("workspace")
	s := testSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer "+access || r.Header.Get("ChatGPT-Account-Id") != "workspace" || r.Header.Get("originator") != "flashclaw" || r.Header.Get("Accept") != "text/event-stream" {
			t.Error("wrong inference request")
		}
		var req struct {
			Model              string
			Store              *bool
			Stream             bool
			Input              []inputItem
			Instructions       string
			Tools              json.RawMessage
			PreviousResponseID string `json:"previous_response_id"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "test-model" || req.Store == nil || *req.Store || !req.Stream || req.Instructions != prompt || req.Tools != nil || req.PreviousResponseID != "" || len(req.Input) != 3 {
			t.Error("wrong request body")
			w.WriteHeader(400)
			return
		}
		roles := []string{"user", "assistant", "user"}
		text := []string{"first", "prior", "follow-up"}
		for i, item := range req.Input {
			if item.Type != "message" || item.Role != roles[i] || len(item.Content) != 1 || item.Content[0]["text"] != text[i] {
				t.Errorf("wrong history item %d: %#v", i, item)
				continue
			}
			if i == 1 {
				a, ok := item.Content[0]["annotations"].([]any)
				if item.Status != "completed" || item.Content[0]["type"] != "output_text" || !ok || len(a) != 0 {
					t.Error("wrong assistant replay shape")
				}
			} else if item.Content[0]["type"] != "input_text" || item.Status != "" {
				t.Error("wrong user replay shape")
			}
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"final text\"}]}]}}\n\n")
	}))
	if err := os.MkdirAll(s.state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(s.state, tokenFile), credentials{Access: access, Refresh: "refresh", Account: "workspace", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	m, err := NewModel(s, "test-model", prompt)
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "first"}, {Role: "assistant", Content: "prior"}, {Role: "user", Content: "follow-up"}})
	if err != nil || got != "final text" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestFailureNeverReturnsPartialText(t *testing.T) {
	delta := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
	for _, tt := range []struct {
		name, typ, body string
		status          int
		want            error
	}{
		{"partial EOF", "text/event-stream", delta, 200, ErrProtocol},
		{"sentinel only", "text/event-stream", delta + "data: [DONE]\n\n", 200, ErrProtocol},
		{"partial quota", "text/event-stream", delta + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"usage_limit_reached\"}}}\n\n", 200, ErrQuota},
		{"HTML success", "text/html", "<body>private error</body>", 200, ErrProtocol},
		{"unauthorized", "application/json", `{"error":{"message":"private error"}}`, 401, ErrLoginRequired},
		{"quota", "application/json", `{"error":{"type":"usage_not_included","message":"private error"}}`, 429, ErrQuota},
		{"rate", "application/json", `{"error":{"code":"rate_limit_exceeded"}}`, 429, ErrRateLimited},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, err := readResponse(&http.Response{StatusCode: tt.status, Header: http.Header{"Content-Type": {tt.typ}}, Body: io.NopCloser(strings.NewReader(tt.body))})
			if v.text != "" || !errors.Is(err, tt.want) || strings.Contains(err.Error(), "private error") {
				t.Fatalf("got %q, %v", v.text, err)
			}
		})
	}
}
