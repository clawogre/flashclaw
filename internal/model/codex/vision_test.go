package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestVisionRequestAndTraceIsolation(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	img, err := vision.Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	wantURL := img.DataURL()
	for _, backend := range []string{"openai", "codex"} {
		for _, tc := range []struct {
			name, caption, echo string
			status, calls       int
		}{
			{name: "photo and caption with continuation", caption: "Describe this fixture.", status: 200, calls: 2},
			{name: "photo only", status: 200, calls: 1},
			{name: "endpoint rejects vision", caption: "This is a fixture.", status: 400, calls: 1},
			{name: "blocks assistant echo", status: 200, calls: 1, echo: "text"},
			{name: "blocks escaped tool echo", status: 200, calls: 1, echo: "tool"},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				dir := traceArchiveDir(t)
				ctx, recorder, sink := tracedContextWithArchive(t, true, dir, t.TempDir())
				// The endpoint may echo the original image in its response, including
				// errors. Neither trace bodies nor private archive files may store it.
				const derived = "synthetic description of the image"
				workspace := t.TempDir()
				if err := os.WriteFile(filepath.Join(workspace, "fixture.txt"), []byte("synthetic data"), 0600); err != nil {
					t.Fatal(err)
				}
				attempt := 0
				handler := func(w http.ResponseWriter, r *http.Request) {
					attempt++
					checkVisionRequest(t, r, backend, tc.caption, wantURL, attempt)
					if tc.status != http.StatusOK {
						w.WriteHeader(tc.status)
						fmt.Fprintf(w, `{"error":{"message":%q}}`, wantURL)
						return
					}
					if tc.echo != "" {
						writeVisionEcho(t, w, backend, tc.echo, wantURL)
						return
					}
					if backend == "codex" {
						if attempt == 1 && tc.calls == 2 {
							emitCompletion(w, functionCall("fixture-call", "read_file", `{"path":"fixture.txt"}`))
						} else {
							responseEvent(w, map[string]any{"type": "message", "role": "assistant", "echo": wantURL, "content": []any{map[string]string{"type": "output_text", "text": derived}}})
						}
					} else if attempt == 1 && tc.calls == 2 {
						fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"fixture-call","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"fixture.txt\"}"}}]},"finish_reason":"tool_calls"}]}`)
					} else {
						fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q,"echo":%q},"finish_reason":"stop"}]}`, derived, wantURL)
					}
				}
				var provider conversation.Model
				runner := imageBlindTool{t: t}
				if backend == "codex" {
					p := syntheticCodex(t, false, handler)
					if tc.calls == 2 || tc.echo == "tool" {
						p.tools = &runner
					}
					provider = p
				} else {
					p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
						defer r.Body.Close()
						w := httptest.NewRecorder()
						handler(w, r)
						return w.Result(), nil
					})
					if tc.calls == 2 || tc.echo == "tool" {
						p.WithTools(tools.New(workspace))
					}
					provider = p
				}
				reply, err := provider.Complete(conversation.WithModelImage(ctx, img), []conversation.Message{
					{Role: "user", Content: "old request"}, {Role: "assistant", Content: "old answer"}, {Role: "user", Content: tc.caption},
				})
				switch {
				case tc.echo != "":
					if err == nil || err.Error() != "model response included image input data" || reply != "" || runner.invocations.Load() != 0 {
						t.Fatal("model echo reached downstream processing or diagnostic error")
					}
				case tc.status == http.StatusOK:
					if err != nil || reply != derived {
						t.Fatal("unexpected result for valid visual response")
					}
				default:
					if err == nil || reply != "" || strings.Contains(err.Error(), wantURL) {
						t.Fatal("unexpected visual rejection or raw diagnostic output")
					}
				}
				if attempt != tc.calls {
					t.Fatalf("got %d requests, want %d", attempt, tc.calls)
				}
				recorder.Close()
				_, requests := traceAttempts(t, sink.snapshot(), backend+".complete", tc.calls)
				for _, span := range requests {
					if attr(span, traceMetadata+"input_omitted") != "vision_input" || attr(span, traceMetadata+"output_omitted") != "vision_input" ||
						attr(span, traceInput) != "" || attr(span, traceOutput) != "" || attr(span, traceMetadata+"input_archive_ref") != "" ||
						attr(span, traceMetadata+"output_archive_ref") != "" || strings.Contains(span.String(), wantURL) || strings.Contains(span.String(), derived) {
						t.Fatal("visual request or response content reached tracing")
					}
				}
				if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
					t.Fatalf("visual trace generated an archive file: count=%d, err=%v", len(files), err)
				}
			})
		}
	}
}

type imageBlindTool struct {
	countTool
	t *testing.T
}

func (x *imageBlindTool) Execute(ctx context.Context, name, args string) string {
	if _, url, err := conversation.TakeModelImageURL(ctx, []conversation.Message{{Role: "user"}}); url != "" || err != nil {
		x.t.Fatal("tool context could access the original image")
	}
	return x.countTool.Execute(ctx, name, args)
}

func writeVisionEcho(t *testing.T, w http.ResponseWriter, backend, kind, url string) {
	t.Helper()
	_, data, ok := strings.Cut(url, ",")
	if !ok || len(data) == 0 {
		t.Fatal("empty image fixture payload")
	}
	// Use a bare base64 value with a nested JSON escape to exercise detection
	// on decoded arguments as well as direct assistant text.
	args := fmt.Sprintf(`{"path":"\u%04x%s"}`, data[0], data[1:])
	if backend == "codex" {
		if kind == "tool" {
			emitCompletion(w, functionCall("fixture-call", "read_file", args))
		} else {
			emitCompletion(w, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": url}}})
		}
		return
	}
	if kind == "tool" {
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"fixture-call","type":"function","function":{"name":"read_file","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, args)
	} else {
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, url)
	}
}

func checkVisionRequest(t *testing.T, r *http.Request, backend, caption, wantURL string, attempt int) {
	t.Helper()
	type message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	var wire struct {
		Messages []message `json:"messages"`
		Input    []message `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
		t.Fatalf("invalid JSON request: %v", err)
	}
	messages, current, imageType, textType := wire.Messages, 3, "image_url", "text"
	if backend == "codex" {
		messages, current, imageType, textType = wire.Input, 2, "input_image", "input_text"
	}
	wantAfter := 0
	if attempt == 2 {
		wantAfter = 2
	}
	if len(messages) != current+1+wantAfter || messages[current].Role != "user" {
		t.Fatalf("unexpected message list on attempt %d: count=%d", attempt, len(messages))
	}
	var parts []struct {
		Type, Text string
		URL        json.RawMessage `json:"image_url"`
		Detail     string          `json:"detail"`
	}
	if err := json.Unmarshal(messages[current].Content, &parts); err != nil {
		t.Fatalf("missing visual content array: %v", err)
	}
	if caption != "" {
		if len(parts) < 1 || parts[0].Type != textType || parts[0].Text != caption {
			t.Fatal("missing caption in the current user message")
		}
		parts = parts[1:]
	}
	if len(parts) != 1 || parts[0].Type != imageType {
		t.Fatal("missing unique image in the current user message")
	}
	var got string
	if backend == "codex" {
		if err := json.Unmarshal(parts[0].URL, &got); err != nil || parts[0].Detail != "auto" {
			t.Fatal("wrong Responses image wire shape")
		}
	} else {
		var url struct{ URL string }
		if err := json.Unmarshal(parts[0].URL, &url); err != nil {
			t.Fatal("wrong Chat Completions image wire shape")
		}
		got = url.URL
	}
	if got != wantURL {
		t.Fatal("wrong normalized image bytes")
	}
	for i, msg := range messages {
		if i != current && bytes.Contains(msg.Content, []byte(wantURL)) {
			t.Fatal("image appeared outside the current user message")
		}
	}
}

func TestVisionInputRejectsMissingCurrentUserMessage(t *testing.T) {
	p := syntheticCodex(t, false, func(http.ResponseWriter, *http.Request) { t.Fatal("invalid vision context reached the transport") })
	ctx := conversation.WithModelImage(context.Background(), vision.Image{})
	for _, messages := range [][]conversation.Message{
		nil,
		{{Role: "assistant", Content: "prior result"}},
		{{Role: "user", ToolRound: &conversation.ToolRound{}}},
		{{Role: "user", Content: "empty image fixture"}},
	} {
		if _, err := p.Complete(ctx, messages); err == nil {
			t.Fatal("invalid vision context accepted")
		}
	}
}

func TestVisionRequestStopsAtEncodedBudget(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	img, err := vision.Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		max  int
		p    conversation.Model
	}{
		{"OpenAI", 1 << 20, traceOpenAI(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("oversized OpenAI image request reached the transport")
			return nil, nil
		})},
		{"Codex", 2 << 20, syntheticCodex(t, false, func(http.ResponseWriter, *http.Request) {
			t.Fatal("oversized Codex image request reached the transport")
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := conversation.WithModelImage(t.Context(), img)
			_, err := tc.p.Complete(ctx, []conversation.Message{{Role: "user", Content: strings.Repeat("z", tc.max)}})
			if err == nil || !strings.Contains(err.Error(), "exceeds size limit") {
				t.Fatalf("wanted local request size error, got %v", err)
			}
		})
	}
}
