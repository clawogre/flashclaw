package model

import (
	"encoding/json"
	"errors"
	"net/http"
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

func TestCopilotFileLogAssociatesProtocolUsageAndCompletion(t *testing.T) {
	const responses = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"fixture"}]}],"usage":{"input_tokens":11,"output_tokens":7}}}`
	const messages = `{"type":"message_start","message":{"role":"assistant","usage":{"input_tokens":11}}}
{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"fixture"}}
{"type":"content_block_stop","index":0}
{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}
{"type":"message_stop"}`
	for _, fixture := range []struct{ id, path, stream string }{{"gpt-fixture", copilotResponsesPath, responses}, {"claude-fixture", copilotMessagesPath, messages}} {
		t.Run(fixture.id, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			ctx := servicelog.WithTurn(servicelog.WithLogger(t.Context(), daily.Logger()), "copilot-fixture")
			session := NewCopilotSession(filepath.Join(t.TempDir(), "state"))
			require.NoError(t, session.saveToken(ctx, fixtureCopilotToken))
			calls := 0
			session.client.Transport = copilotTransport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case copilotAccountURL:
					return copilotFixtureResponse(200, "application/json", fixtureCopilotAccount), nil
				case fixtureCopilotOrigin + "/models":
					return copilotFixtureResponse(200, "application/json", fixtureCopilotCatalog), nil
				case fixtureCopilotOrigin + fixture.path:
					calls++
					if calls == 2 {
						return copilotFixtureResponse(http.StatusNotFound, "application/json", `{"error":"synthetic"}`), nil
					}
					return copilotFixtureResponse(200, "text/event-stream", "data: "+strings.ReplaceAll(fixture.stream, "\n", "\n\ndata: ")+"\n\n"), nil
				default:
					t.Error("unexpected Copilot request or protocol fallback")
					return nil, errors.New("unexpected fixture request")
				}
			})
			m := session.NewModel(fixture.id, "fixture instructions")
			input := []conversation.Message{{Role: "user", Content: "fixture prompt"}}
			reply, err := m.Complete(ctx, input)
			require.NoError(t, err)
			assert.Equal(t, "fixture", reply)
			_, err = m.Complete(ctx, input)
			require.ErrorIs(t, err, conversation.ErrTopicModelUnavailable)
			assert.Equal(t, 2, calls)

			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			byMessage := make(map[string][]map[string]any)
			for _, path := range paths {
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.NotContains(t, string(raw), fixtureCopilotToken)
				for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row["backend"] != "github-copilot" {
						continue
					}
					assert.Equal(t, fixture.id, row["model"])
					assert.Equal(t, fixture.path, row["protocol"])
					assert.Equal(t, "copilot-fixture", row["turn_id"])
					msg, _ := row["msg"].(string)
					byMessage[msg] = append(byMessage[msg], row)
				}
			}
			dispatch, finish, usage := byMessage["model request dispatch"], byMessage["model request finished"], byMessage["model usage received"]
			require.Len(t, dispatch, 2)
			require.Len(t, finish, 2)
			require.NotEqual(t, dispatch[0]["request_id"], dispatch[1]["request_id"])
			for i, row := range finish {
				require.NotEmpty(t, row["request_id"])
				assert.Equal(t, dispatch[i]["request_id"], row["request_id"])
				assert.EqualValues(t, 1, row["attempt"])
			}
			assert.Equal(t, "success", finish[0]["outcome"])
			assert.Equal(t, "failed", finish[1]["outcome"])
			assert.Equal(t, "http_status", finish[1]["phase"])
			var actualInput, actualOutput float64
			for _, row := range usage {
				assert.Equal(t, dispatch[0]["request_id"], row["request_id"])
				assert.EqualValues(t, 1, row["attempt"])
				i, _ := row["input_tokens"].(float64)
				o, _ := row["output_tokens"].(float64)
				actualInput += i
				actualOutput += o
			}
			assert.EqualValues(t, 11, actualInput)
			assert.EqualValues(t, 7, actualOutput)
		})
	}
}
