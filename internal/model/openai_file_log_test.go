package model

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestOpenAIJSONFileLog(t *testing.T) {
	const request = `{"model":"fixture", "messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,YXR0YWNobWVudA=="}}]}], "other":"keep this"}`
	const loggedRequest = `{"model":"fixture", "messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,[attachment omitted]"}}]}], "other":"keep this"}`
	transportErr := errors.New("synthetic connection refused")
	for _, tc := range []struct {
		name, body, logged, failure string
		status                      int
	}{
		{"success", `{"choices":[], "extension":{"keep":true}}`, `{"choices":[], "extension":{"keep":true}}`, "", 200},
		{"HTTP error", `{"error":{"message":"data:image\/png;base64,SGVsbG8\/PQ=="},"file":{"filename":"synthetic.txt","file_\u0064ata":"c2Vjb25k", "YXVkaW8"}}`,
			`{"error":{"message":"data:image/png;base64,[attachment omitted]"},"file":{"filename":"synthetic.txt","file_\u0064ata":"[attachment omitted]"}}`, "", 400},
		{"audio response", `{"choices":[{"message":{"audio":{"id":"fixture-audio","data":"YXVkaW8=","transcript":"keep"}}}],"data":"ordinary text"}`,
			`{"choices":[{"message":{"audio":{"id":"fixture-audio","data":"[attachment omitted]","transcript":"keep"}}}],"data":"ordinary text"}`, "", 200},
		{"malformed JSON", `{"choices":`, `{"choices":`, "invalid_json", 200},
		{"no response", "", "", "no_response", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			ctx := servicelog.WithRequest(servicelog.WithLogger(t.Context(), daily.Logger()))
			provider := &OpenAI{endpoint: "https://fixture.invalid/chat/completions", key: "synthetic-auth-header", name: "fixture",
				http: &http.Client{Transport: summaryTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					wire, err := io.ReadAll(req.Body)
					assert.NoError(t, err)
					assert.Equal(t, request, string(wire))
					if tc.status == 0 {
						return nil, transportErr
					}
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, err = io.WriteString(w, tc.body)
					assert.NoError(t, err)
					return w.Result(), nil
				})}}
			_, err = provider.chat(ctx, []byte(request), false, "model.chat", 1, false, func(openAIChoice) error { return nil })
			if tc.status == 200 && tc.failure == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			file, err := os.ReadFile(paths[0])
			require.NoError(t, err)
			for _, marker := range []string{"synthetic-auth-header", "YXR0YWNobWVudA", "SGVsbG8", "c2Vjb25k"} {
				assert.NotContains(t, string(file), marker)
			}
			var id, failure, diagnostic string
			var status int
			bodies := make(map[string]string)
			for line := range strings.SplitSeq(strings.TrimSpace(string(file)), "\n") {
				var entry struct {
					Message   string `json:"msg"`
					RequestID string `json:"request_id"`
					Attempt   int    `json:"attempt"`
					Direction string `json:"direction"`
					Body      string `json:"body"`
					Status    int    `json:"http_status"`
					Outcome   string `json:"outcome"`
					Error     string `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(line), &entry))
				if id == "" {
					id = entry.RequestID
				}
				assert.NotEmpty(t, id)
				assert.Equal(t, id, entry.RequestID)
				assert.Equal(t, 1, entry.Attempt)
				switch entry.Message {
				case "model JSON body":
					assert.Equal(t, "complete", entry.Outcome)
					bodies[entry.Direction] = entry.Body
				case "model HTTP response":
					status = entry.Status
				case "model JSON failure":
					failure, diagnostic = entry.Outcome, entry.Error
				}
			}
			assert.Equal(t, loggedRequest, bodies["request"])
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.failure, failure)
			if tc.status == 0 {
				assert.NotContains(t, bodies, "response")
				assert.Contains(t, diagnostic, transportErr.Error())
			} else {
				assert.Equal(t, tc.logged, bodies["response"])
			}
		})
	}
}
