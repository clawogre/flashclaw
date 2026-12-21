package codex

import (
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
)

// Exercise the wire exporter, real tool replay and the SQLite reset boundary.
func TestOTLPTurnToolRoundTrip(t *testing.T) {
	ws := t.TempDir()
	const content = "fixture release: Friday"
	require.NoError(t, os.WriteFile(filepath.Join(ws, "release.txt"), []byte(content), 0600))
	var instructions string
	count := 0
	m := mockLocalModel(t, func(w http.ResponseWriter, r *http.Request) {
		count++
		var body struct {
			Instructions string `json:"instructions"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Contains(t, body.Instructions, "Test instructions")
		instructions = body.Instructions
		if count == 1 {
			emitCompletion(w, functionCall("c1", "read_file", `{"path":"release.txt"}`))
			return
		}
		if count == 2 {
			pre := followUpTestAnswer("Checking the file. ")
			pre["phase"] = "commentary"
			final := followUpTestAnswer("Friday.")
			final["phase"] = "final_answer"
			emitCompletion(w, pre, final)
			return
		}
		emitCompletion(w, followUpTestAnswer("Friday."))
	}).WithTools(tools.New(ws))
	spans := make(chan *tracepb.Span, 16)
	client := &http.Client{Transport: summaryTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		z, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		raw, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		var batch collector.ExportTraceServiceRequest
		if err = proto.Unmarshal(raw, &batch); err != nil {
			return nil, err
		}
		for _, res := range batch.ResourceSpans {
			for _, scope := range res.ScopeSpans {
				for _, s := range scope.Spans {
					spans <- s
				}
			}
		}
		return httptest.NewRecorder().Result(), nil
	})}
	r, err := tracing.New(config.Tracing{CaptureContent: true, Outputs: []string{"otlp"}, Endpoint: "https://collector.example.invalid/v1/traces"}, t.TempDir(), nil, client)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	_, channels := storetest.Open(t, t.TempDir())
	key := conversation.Key{ChatID: 42}
	history := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
	s := conversation.New(m, history, key)
	base := r.Context(t.Context())
	var ids []string
	questions := []string{"Read the release file.", "Which day was that?", "New conversation."}
	for i, q := range questions {
		if i == 2 {
			require.NoError(t, s.Reset(base))
		}
		ctx, turn := tracing.StartTurn(base, "fixture.turn", "")
		ids = append(ids, tracing.TurnTraceID(ctx))
		tracing.TurnInput(ctx, q)
		var segment tracing.FinalSegment
		ctx = conversation.WithFinalReplyPartsFilter(ctx, segment.Join)
		reply, err := s.Reply(ctx, q)
		require.NoError(t, err)
		if i == 0 {
			assert.Contains(t, reply, "Checking the file.")
			assert.Contains(t, reply, "Friday.")
		}
		tracing.TurnOutput(ctx, segment.Text(reply))
		turn.End(nil)
	}
	r.Close()
	require.Len(t, spans, 8)
	close(spans)
	groups := map[string][]*tracepb.Span{}
	for span := range spans {
		key := hex.EncodeToString(span.TraceId)
		groups[key] = append(groups[key], span)
	}
	require.Len(t, groups, 3)
	var sessions []string
	for i, id := range ids {
		var root *tracepb.Span
		for _, sp := range groups[id] {
			if len(sp.ParentSpanId) == 0 {
				root = sp
			}
		}
		require.NotNil(t, root)
		assert.Equal(t, questions[i], attr(root, "input.value"))
		assert.Equal(t, "Friday.", attr(root, "output.value"))
		session := attr(root, "session.id")
		require.NotEmpty(t, session)
		sessions = append(sessions, session)
		var replay, tool bool
		for _, sp := range groups[id] {
			if sp == root {
				continue
			}
			assert.Equal(t, root.SpanId, sp.ParentSpanId)
			assert.Equal(t, session, attr(sp, "session.id"))
			if sp.Name == "execute_tool read_file" {
				tool = true
				assert.Contains(t, attr(sp, "gen_ai.tool.call.result"), content)
				continue
			}
			input := attr(sp, "gen_ai.input.messages")
			assert.NotEmpty(t, input)
			assert.Empty(t, attr(sp, "flashclaw.input"))
			assert.Contains(t, attr(sp, "gen_ai.tool.definitions"), `"read_file"`)
			var sys []map[string]string
			require.NoError(t, json.Unmarshal([]byte(attr(sp, "gen_ai.system_instructions")), &sys))
			assert.Equal(t, []map[string]string{{"type": "text", "content": instructions}}, sys)
			var messages []struct {
				Role  string
				Parts []map[string]any
			}
			require.NoError(t, json.Unmarshal([]byte(input), &messages))
			if i == 2 {
				assert.NotContains(t, input, content)
				assert.NotContains(t, input, questions[0])
			}
			if i == 0 && len(messages) >= 4 {
				replay = true
				output := attr(sp, "gen_ai.output.messages")
				assert.Contains(t, output, "Checking the file.")
				assert.Contains(t, output, "Friday.")
				last := messages[len(messages)-4:]
				assert.Equal(t, "system", last[0].Role)
				assert.Equal(t, "user", last[1].Role)
				assert.Equal(t, "assistant", last[2].Role)
				assert.Equal(t, "tool", last[3].Role)
				assert.Equal(t, map[string]any{"type": "tool_call", "id": "c1", "name": "read_file", "arguments": map[string]any{"path": "release.txt"}}, last[2].Parts[0])
				p := last[3].Parts[0]
				assert.Equal(t, "tool_call_response", p["type"])
				assert.Equal(t, "c1", p["id"])
				assert.Contains(t, p["response"], content)
			}
		}
		if i == 0 {
			assert.True(t, replay)
			assert.True(t, tool)
		}
	}
	assert.Equal(t, sessions[0], sessions[1])
	assert.NotEqual(t, sessions[1], sessions[2])
	assert.Equal(t, 4, count)
}
