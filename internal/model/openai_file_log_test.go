package model

import (
	"context"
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

	"flashclaw/internal/conversation"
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
		{"HTTP error", `{"error":{"message":"data:text\/plain;charset=UTF-8;name=a%20b.txt;base64,SGVsbG8%2FPQ=="},"file":{"filename":"synthetic.txt","file_\u0064ata":"c2Vjb25k"}}`,
			`{"error":{"message":"data:text/plain;charset=UTF-8;name=a%20b.txt;base64,[attachment omitted]"},"file":{"filename":"synthetic.txt","file_\u0064ata":"[attachment omitted]"}}`, "", 400},
		{"audio response", `{"choices":[{"message":{"audio":{"id":"fixture-audio","data":"YXVkaW8=","transcript":"keep"}}}],"data":"ordinary text"}`,
			`{"choices":[{"message":{"audio":{"id":"fixture-audio","data":"[attachment omitted]","transcript":"keep"}}}],"data":"ordinary text"}`, "", 200},
		{"default type and percent-encoded attachment", `{"choices":[],"extension":"before data:;charset=UTF-8,plain%20attachment after"}`,
			`{"choices":[],"extension":"before data:;charset=UTF-8,[attachment omitted] after"}`, "", 200},
		{"ambiguous data URL boundary", `{"choices":[],"extension":"data:text/plain;charset=not a safe header;base64,AMBIGUOUS_ATTACHMENT"}`,
			`{"choices":[],"extension":"[attachment omitted]"}`, "", 200},
		{"apostrophe in full text attachment URL", `{"choices":[],"file_url":"data:text/plain,editor's%20PRIVATE_TEXT_TAIL"}`,
			`{"choices":[],"file_url":"data:text/plain,[attachment omitted]"}`, "", 200},
		{"Markdown Base64 image with adjacent text", `{"choices":[],"extension":"![icon](data:image/png;base64,TUFSSw==)Keep this text"}`,
			`{"choices":[],"extension":"![icon](data:image/png;base64,[attachment omitted])Keep this text"}`, "", 200},
		{"malformed JSON", `{"choices":`, `{"choices":`, "invalid_json", 200},
		{"no response", "", "", "no_response", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, readLog := openAIFileLogFixture(t)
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
			_, err := provider.chat(ctx, []byte(request), false, "model.chat", 1, false, func(openAIChoice) error { return nil })
			if tc.status == 200 && tc.failure == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			file := readLog()
			for _, marker := range []string{"synthetic-auth-header", "YXR0YWNobWVudA", "SGVsbG8", "c2Vjb25k", "YXVkaW8", "plain%20attachment", "AMBIGUOUS_ATTACHMENT", "PRIVATE_TEXT_TAIL", "TUFSSw=="} {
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

func openAIFileLogFixture(t *testing.T) (context.Context, func() string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx := servicelog.WithRequest(servicelog.WithLogger(t.Context(), daily.Logger()))
	return ctx, func() string {
		paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
		require.NoError(t, err)
		require.Len(t, paths, 1)
		data, err := os.ReadFile(paths[0])
		require.NoError(t, err)
		return string(data)
	}
}

func TestOpenAIResponseFileLogAtComplete(t *testing.T) {
	for _, tc := range []struct {
		name, body, contentType, bodyOutcome, phase, outcome, detail, userError string
		strict                                                                  bool
	}{
		{name: "valid JSON mislabeled as binary", body: finalOpenAIResponse, contentType: "application/octet-stream", bodyOutcome: "complete"},
		{name: "actual binary", body: "\x00\xffBIN_SENTINEL", contentType: "application/octet-stream", bodyOutcome: "non_text",
			phase: "decode_response", outcome: "invalid_json", detail: "invalid character", userError: "invalid model response"},
		{name: "valid JSON wrong field type", body: `{"choices":true}`, contentType: "application/json", bodyOutcome: "complete",
			phase: "decode_response", outcome: "invalid_response_structure", detail: "choices", userError: "invalid model response"},
		{name: "strict JSON wrong field type", body: `{"choices":true}`, contentType: "application/json", bodyOutcome: "complete", strict: true,
			phase: "decode_response", outcome: "invalid_response_structure", detail: "/choices: expected array, got boolean", userError: "invalid model response"},
		{name: "strict JSON duplicate unknown key", body: `{"DUPLICATE_PRIVATE_KEY":1,"DUPLICATE_PRIVATE_KEY":2}`, contentType: "application/json", bodyOutcome: "complete", strict: true,
			phase: "decode_response", outcome: "invalid_response_structure", detail: "duplicate JSON field at /[unknown field]", userError: "invalid model response"},
		{name: "valid response structure no answer", body: `{"choices":[{"message":{"role":"assistant","content":" "},"finish_reason":"stop"}]}`,
			contentType: "application/json", bodyOutcome: "complete", phase: "validate_response", outcome: "response_rejected",
			detail: "model returned no text", userError: "model returned no text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, readLog := openAIFileLogFixture(t)
			p := &OpenAI{endpoint: "https://fixture.invalid/chat/completions", key: "fixture", name: "fixture",
				http: &http.Client{Transport: summaryTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", tc.contentType)
					_, err := io.WriteString(w, tc.body)
					assert.NoError(t, err)
					return w.Result(), nil
				})}}
			if tc.strict {
				p.tools = &openAIToolStub{}
			}
			reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
			if tc.userError == "" {
				require.NoError(t, err)
				assert.Equal(t, "plain answer", reply)
			} else {
				require.EqualError(t, err, tc.userError)
			}
			var responses, failures int
			log := readLog()
			assert.NotContains(t, log, "BIN_SENTINEL")
			for line := range strings.SplitSeq(strings.TrimSpace(log), "\n") {
				var row map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &row))
				switch {
				case row["msg"] == "model JSON body" && row["direction"] == "response":
					responses++
					assert.Equal(t, tc.bodyOutcome, row["outcome"])
					if tc.bodyOutcome == "complete" {
						assert.Equal(t, tc.body, row["body"])
					} else {
						assert.NotContains(t, row, "body")
					}
				case row["msg"] == "model JSON failure":
					failures++
					assert.Equal(t, tc.phase, row["phase"])
					assert.Equal(t, tc.outcome, row["outcome"])
					assert.Contains(t, row["error"], tc.detail)
					assert.NotContains(t, row["error"], "DUPLICATE_PRIVATE_KEY")
				}
			}
			assert.Equal(t, 1, responses)
			if tc.userError == "" {
				assert.Zero(t, failures)
			} else {
				assert.Equal(t, 1, failures)
			}
		})
	}
}

func TestOpenAIToolRoundFileLogOmitsNestedAttachments(t *testing.T) {
	ctx, readLog := openAIFileLogFixture(t)
	const file = "RklMRV9QQVlMT0FE"
	const image = "SU1BR0VfUEFZTE9BRA=="
	const audio = "QVVESU9fUEFZTE9BRA=="
	args := `{"file_data":"` + file + `","b64_json":"` + image + `","input_audio":{"format":"wav","data":"` + audio + `"},"query":"original lookup"}`
	cleanArgs := `{"file_data":"[attachment omitted]","b64_json":"[attachment omitted]","input_audio":{"format":"wav","data":"[attachment omitted]"},"query":"original lookup"}`
	result := `{"file_data":"` + file + `","message":"original result"}`
	cleanResult := `{"file_data":"[attachment omitted]","message":"original result"}`
	call := fakeOpenAICall("call_nested", args)
	plain := fakeOpenAICall("call_plain", ` {"data":"plain tool argument"} `)
	provider, requests := newMockOpenAI(t, func(i int, req openAIRequest) string {
		if i == 0 {
			return fakeOpenAIBatch(call, plain)
		}
		var arguments, toolResult string
		for _, msg := range req.Messages {
			if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
				arguments = msg.ToolCalls[0].Function.Arguments
			}
			if msg.Role == "tool" && msg.ToolCallID == call.ID && msg.Content != nil {
				toolResult = *msg.Content
			}
		}
		assert.Equal(t, args, arguments, "wire arguments are unchanged")
		assert.Equal(t, result, toolResult, "wire result is unchanged")
		return finalOpenAIResponse
	})
	provider.tools = &openAIToolStub{execute: func(_ context.Context, _, arg string) string {
		if arg == args {
			return result
		}
		return "ordinary text result"
	}}
	reply, err := provider.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
	require.NoError(t, err)
	assert.Equal(t, "plain answer", reply)
	assert.EqualValues(t, 2, requests.Load())
	log := readLog()
	for _, sentinel := range []string{file, image, audio} {
		assert.NotContains(t, log, sentinel)
	}
	var response, followUp bool
	for line := range strings.SplitSeq(strings.TrimSpace(log), "\n") {
		var entry struct {
			Message   string `json:"msg"`
			Direction string `json:"direction"`
			Body      string `json:"body"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry.Message != "model JSON body" || !strings.Contains(entry.Body, "call_nested") {
			continue
		}
		encodedArgs, _ := json.Marshal(cleanArgs)
		encodedPlain, _ := json.Marshal(plain.Function.Arguments)
		assert.Contains(t, entry.Body, string(encodedArgs))
		assert.Contains(t, entry.Body, string(encodedPlain))
		switch entry.Direction {
		case "response":
			response = true
		case "request":
			followUp = true
			encodedResult, _ := json.Marshal(cleanResult)
			assert.Contains(t, entry.Body, string(encodedResult))
		}
	}
	assert.True(t, response)
	assert.True(t, followUp)
}
