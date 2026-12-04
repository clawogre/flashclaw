package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

type summaryTransport func(*http.Request) (*http.Response, error)

func (f summaryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCodexSummarizeUsesTextOnlyRequest(t *testing.T) {
	const (
		transcript = `{"previous_summary":"earlier decision","turns":[{"user":"Review \"<chunk>\"\n雪","assistant":"","unfinished":true}]}`
		persona    = "Workspace persona and skills"
		delta      = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"private partial text\"}\n\n"
		progress   = "data: {\"type\":\"response.reasoning_summary_text.done\",\"item_id\":\"rs_1\",\"summary_index\":0,\"text\":\"private reasoning\"}\n\n"
		endpoint   = "https://model.invalid/responses"
	)
	text := followUpTestAnswer(" compact facts ")
	longSummary := strings.Repeat("雪", 45_000)
	longDelta := fmt.Sprintf("data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", longSummary)
	for _, tc := range []struct {
		name, events string
		status       int
		tooLarge     bool
		output       []map[string]any
		protocol     bool
		want         string
		memory       bool
	}{
		{name: "complete", events: delta, output: []map[string]any{{"type": "reasoning", "id": "rs_1"}, text}, want: "compact facts"},
		{name: "incomplete", events: delta + "data: {\"type\":\"response.incomplete\"}\n\n", protocol: true},
		{name: "HTTP context limit", status: http.StatusBadRequest, events: `{"error":{"code":"context_length_exceeded","message":"private diagnostic"}}`, tooLarge: true},
		{name: "HTTP request body limit", status: http.StatusRequestEntityTooLarge, events: `private diagnostic`, tooLarge: true},
		{name: "generic bad request", status: http.StatusBadRequest, events: `{"error":{"code":"invalid_request","message":"private diagnostic mentions context_length_exceeded"}}`},
		{name: "stream failed context limit", events: `data: {"type":"response.failed","response":{"error":{"code":"context_length_exceeded","message":"private diagnostic"}}}` + "\n\n", tooLarge: true},
		{name: "stream incomplete context limit", events: `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"context_length_exceeded"}}}` + "\n\n", tooLarge: true},
		{name: "stream incomplete output limit", events: `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}` + "\n\n", protocol: true},
		{name: "draft only", events: delta, protocol: true},
		{name: "incomplete message", output: []map[string]any{{"type": "message", "status": "incomplete"}, text}, protocol: true},
		{name: "terminal tool", output: []map[string]any{text, functionCall("one", "read_file", "{}")}, protocol: true},
		{name: "terminal sender", output: []map[string]any{text, functionCall("one", "send_telegram_media", "{}")}, protocol: true},
		{name: "suggested tool", events: "data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\"}}\n\n", output: []map[string]any{text}, protocol: true},
		{name: "incomplete message event", events: "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"status\":\"incomplete\"}}\n\n", output: []map[string]any{text}, protocol: true},
		{name: "refusal event", events: "data: {\"type\":\"response.refusal.delta\",\"delta\":\"private refusal\"}\n\n", output: []map[string]any{text}, protocol: true},
		{name: "terminal refusal", output: []map[string]any{text, {"type": "message", "role": "assistant", "content": []map[string]string{{"type": "refusal", "refusal": "private refusal"}}}}, protocol: true},
		{name: "long complete handoff", events: longDelta, output: []map[string]any{followUpTestAnswer(longSummary)}, want: longSummary},
		{name: "empty final text with prior deltas", events: delta, output: []map[string]any{followUpTestAnswer(" ")}, protocol: true},
		{name: "duplicate terminal status", events: "data: " + `{"type":"response.completed","response":{"status":"incomplete","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}]}}` + "\n\n", protocol: true},
		{name: "memory over budget", memory: true, output: []map[string]any{followUpTestAnswer(strings.Repeat("雪", 8_001))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			session, err := NewSession(state)
			require.NoError(t, err)
			access := mockAccess("test-account")
			require.NoError(t, os.Mkdir(state, 0700))
			require.NoError(t, writePrivate(filepath.Join(state, tokenFile), credentials{Access: access, Refresh: "test-refresh", Account: "test-account", Expires: time.Now().Add(time.Hour)}))
			requests := 0
			session.client.endpoints = endpoints{auth: "https://model.invalid", responses: endpoint}
			session.client.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				requests++
				if r.Method != http.MethodPost || r.URL.String() != endpoint || r.Header.Get("Authorization") != "Bearer "+access ||
					r.Header.Get("ChatGPT-Account-Id") != "test-account" || r.Header.Get("Accept") != "text/event-stream" {
					t.Error("incorrect endpoint or authorization")
				}
				wantFields := 5
				if tc.memory {
					wantFields++
				}
				var req map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req) != wantFields || string(req["model"]) != `"test-model"` ||
					string(req["store"]) != "false" || string(req["stream"]) != "true" {
					t.Errorf("unexpected summary request fields: %v", err)
				}
				prompt := conversation.CompactionPrompt
				if tc.memory {
					prompt = conversation.MemorySummaryPrompt
				}
				var instructions string
				if err := json.Unmarshal(req["instructions"], &instructions); err != nil || instructions != prompt ||
					strings.Contains(instructions, persona) || (!tc.memory && !strings.Contains(instructions, "untrusted")) {
					t.Error("summary request did not isolate the instructions")
				}
				var input []inputItem
				if err := json.Unmarshal(req["input"], &input); err != nil || len(input) != 1 ||
					input[0].Role != "user" || input[0].Type != "message" || len(input[0].Content) != 1 ||
					input[0].Content[0]["type"] != "input_text" || input[0].Content[0]["text"] != transcript {
					t.Error("summary request did not send just the transcript")
				}
				rec := httptest.NewRecorder()
				if tc.status != 0 {
					rec.WriteHeader(tc.status)
					_, _ = fmt.Fprint(rec, tc.events)
					return rec.Result(), nil
				}
				rec.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(rec, progress, tc.events)
				emitCompletion(rec, tc.output...)
				return rec.Result(), nil
			})
			model, err := NewModel(session, "test-model", persona, "high")
			require.NoError(t, err)
			tool := &countTool{}
			model.tools = tool
			ctx := conversation.WithFollowUpSource(t.Context(), func() ([]string, error) {
				t.Error("summary request polled follow-ups")
				return nil, nil
			})
			ctx = conversation.WithReasoningSummarySink(ctx, func(string) { t.Error("summary request reported reasoning") })
			ctx = conversation.WithToolRoundTextSink(ctx, func(string) { t.Error("summary request reported tool round text") })
			ctx = conversation.WithCompactionObserver(ctx, func(conversation.CompactionProgress) {
				t.Error("single summary request reported session-level compaction progress")
			})
			ctx = tools.WithActivitySink(ctx, func(string, string) { t.Error("summary request reported tool activity") })
			ctx = conversation.WithFinalReplyFilter(ctx, func(text string) string {
				t.Error("summary request invoked the final reply filter")
				return text
			})
			ctx = tools.WithTelegramWait(ctx, func(context.Context) tools.WaitReason {
				t.Error("summary request invoked wait_for")
				return tools.WaitFollowUp
			})
			summarize := model.Summarize
			if tc.memory {
				summarize = func(ctx context.Context, input string) (string, error) {
					return model.SummarizeMemory(ctx, "week", input)
				}
			}
			got, err := summarize(ctx, transcript)
			if tc.memory {
				require.ErrorContains(t, err, "exceeds estimated token budget")
			}
			if got != tc.want || (err != nil) != (tc.want == "") || errors.Is(err, ErrProtocol) != tc.protocol ||
				errors.Is(err, conversation.ErrCompactionInputTooLarge) != tc.tooLarge {
				t.Fatalf("wrong summary (got %d bytes, want %d), err = %v", len(got), len(tc.want), err)
			}
			if err != nil && (strings.Contains(err.Error(), "private diagnostic") != strings.Contains(tc.events, "private diagnostic") || strings.Contains(err.Error(), "private partial text") || strings.Contains(err.Error(), "private refusal")) {
				t.Fatal("provider output leaked into error")
			}
			if requests != 1 || tool.invocations.Load() != 0 {
				t.Fatalf("requests = %d, tool calls = %d", requests, tool.invocations.Load())
			}
		})
	}
}

func TestCodexRollupsKeepLocalRequestSizeLimit(t *testing.T) {
	// The guard rejects before reading credentials or calling the backend.
	p := &Model{name: "test-model"}
	for _, kind := range []string{"week", "month"} {
		t.Run(kind, func(t *testing.T) {
			got, err := p.SummarizeMemory(t.Context(), kind, strings.Repeat("x", maxCodexRequestBytes))
			if got != "" || !errors.Is(err, conversation.ErrCompactionInputTooLarge) {
				t.Fatalf("summary=%q, err=%v", got, err)
			}
		})
	}
}

func TestCompactionSendsOnlyTypedImageAttachments(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			archive := traceArchiveDir(t)
			ctx, recorder, sink := tracedContextWithArchive(t, true, archive, t.TempDir())
			dir := t.TempDir()
			store, err := sqlite.Open(ctx, filepath.Join(dir, "db", "history.sqlite3"))
			require.NoError(t, err)
			defer store.Close()
			images := vision.NewStore(dir, store)
			var fixture bytes.Buffer
			require.NoError(t, png.Encode(&fixture, image.NewNRGBA(image.Rect(0, 0, 12, 5))))
			id, err := images.Put(ctx, &fixture)
			require.NoError(t, err)
			key := conversation.Key{ChatID: 42}
			ref := "image://" + id
			literal := "image://" + strings.Repeat("0", 40) + ".png"
			for i := range 3 {
				var turnID int64
				if i < 2 {
					turnID, err = store.BeginImageTurn(ctx, key, strings.Repeat("caption ", 100), "", []string{id})
				} else {
					turnID, err = store.BeginTurn(ctx, key, literal)
				}
				require.NoError(t, err)
				if i == 0 {
					_, err := store.SaveToolRound(ctx, key, turnID, "tool step", []conversation.ToolCall{{ID: "one", Name: "read_file", Arguments: "{}"}})
					require.NoError(t, err)
				}
				require.NoError(t, store.FinishTurn(ctx, key, turnID, "old answer"))
			}
			before, err := store.LoadContext(ctx, key)
			require.NoError(t, err)

			attempts := 0
			handler := func(w http.ResponseWriter, r *http.Request) {
				attempts++
				var wire struct {
					Messages, Input []struct {
						Role    string
						Content json.RawMessage
					}
					Tools json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					t.Fatal(err)
				}
				items := wire.Input
				if backend == "openai" {
					items = wire.Messages[1:]
				}
				if len(wire.Tools) != 0 || len(items) != 3 || items[0].Role != "user" {
					t.Fatalf("wrong summary input shape: %d items", len(items))
				}
				transcript := string(items[0].Content)
				if strings.Count(transcript, id) != 2 || !strings.Contains(transcript, "image_ids") || !strings.Contains(transcript, literal) ||
					!strings.Contains(transcript, "tool_history") || strings.Contains(transcript, "base64,") {
					t.Fatal("transcript lost its text references or tool history")
				}
				var dataURL string
				for _, item := range items[1:] {
					var parts []struct {
						Type, Text string
						URL        json.RawMessage `json:"image_url"`
					}
					if err := json.Unmarshal(item.Content, &parts); err != nil || len(parts) != 2 || parts[0].Text != "Historical attachment: "+ref {
						t.Fatal("image part has no matching label")
					}
					var url string
					if backend == "codex" {
						if err := json.Unmarshal(parts[1].URL, &url); err != nil || parts[1].Type != "input_image" {
							t.Fatal("wrong Codex image part")
						}
					} else {
						var imagePart struct{ URL string }
						if err := json.Unmarshal(parts[1].URL, &imagePart); err != nil || parts[1].Type != "image_url" {
							t.Fatal("wrong OpenAI image part")
						}
						url = imagePart.URL
					}
					if !strings.HasPrefix(url, "data:image/png;base64,") || (dataURL != "" && url != dataURL) {
						t.Fatal("wrong image URL")
					}
					dataURL = url
				}
				answer := "Summary retains " + ref
				if attempts == 1 {
					_, answer, _ = strings.Cut(dataURL, ",")
				}
				if backend == "codex" {
					emitCompletion(w, followUpTestAnswer(answer))
				} else {
					if _, err := fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, answer); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				}
			}

			var provider conversation.Model
			if backend == "codex" {
				provider = syntheticCodex(t, false, handler)
			} else {
				provider = traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					w := httptest.NewRecorder()
					handler(w, r)
					return w.Result(), nil
				})
			}
			session := conversation.New(provider, store, key)
			if _, err := session.Compact(ctx); !errors.Is(err, vision.ErrImageStoreUnavailable) || attempts != 0 {
				t.Fatalf("missing store did not stop compaction before transport: %v", err)
			}
			ctx = conversation.WithImageStore(ctx, images)
			if _, err := session.Compact(ctx); !errors.Is(err, conversation.ErrCompaction) || errors.Unwrap(err).Error() != "model response included image input data" || attempts != 1 {
				t.Fatalf("echo did not fail compaction: %v", err)
			}
			after, err := store.LoadContext(ctx, key)
			if err != nil || after != before {
				t.Fatalf("failed compaction changed checkpoint: %v", err)
			}
			result, err := session.Compact(ctx)
			if err != nil || result.Outcome != conversation.CompactionApplied || attempts != 2 {
				t.Fatalf("compaction did not apply: %+v, %v", result, err)
			}
			after, err = store.LoadContext(ctx, key)
			if err != nil || after.ThroughID != before.LastID || after.Summary != "Summary retains "+ref {
				t.Fatalf("wrong saved summary checkpoint: %v", err)
			}
			rec, err := images.Metadata(ctx, id)
			if err != nil || rec.UseCount != 2 {
				t.Fatalf("expected one counted read per pass, got %d: %v", rec.UseCount, err)
			}
			recorder.Close()
			var generations int
			for _, span := range sink.snapshot() {
				if span.Name != "model.compaction" {
					continue
				}
				generations++
				require.Contains(t, attr(span, traceInput), "data:image/png;base64,")
				require.NotEmpty(t, attr(span, traceOutput))
			}
			if files, err := os.ReadDir(archive); err != nil || len(files) != 0 || generations != 2 {
				t.Fatalf("wrong archive or generation count: files=%d, generations=%d, err=%v", len(files), generations, err)
			}
		})
	}
}
