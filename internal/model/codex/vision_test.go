package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
	"flashclaw/internal/vision"
)

func TestVisionRequestAndTraceIsolation(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 16, 16))))
	img, err := vision.Read(&buf)
	require.NoError(t, err)
	wantURL := img.DataURL()
	for _, backend := range []string{"openai", "codex"} {
		for _, tc := range []struct {
			name, caption, echo string
			status, calls       int
		}{
			{name: "photo and caption with continuation", caption: "Describe this fixture.", status: 200, calls: 2},
			{name: "photo only", status: 200, calls: 1},
			{name: "endpoint rejects vision", caption: "This is a fixture.", status: 400, calls: 1},
			{name: "accepts assistant echo", status: 200, calls: 1, echo: "text"},
			{name: "accepts escaped tool echo", status: 200, calls: 2, echo: "tool"},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				ctx, recorder, sink := tracedContext(t, true)
				// The trace retains the wire response independently of diagnostics.
				const derived = "synthetic description of the image"
				var sent []string
				workspace := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(workspace, "fixture.txt"), []byte("synthetic data"), 0600))
				attempt := 0
				handler := func(w http.ResponseWriter, r *http.Request) {
					attempt++
					var wire bytes.Buffer
					r.Body = struct {
						io.Reader
						io.Closer
					}{io.TeeReader(r.Body, &wire), r.Body}
					if backend == "codex" && tc.echo == "" && tc.calls == 2 {
						request, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						assert.Contains(t, string(request), `"summary":"auto"`)
						r.Body = io.NopCloser(bytes.NewReader(request))
					}
					checkVisionRequest(t, r, backend, tc.caption, wantURL, attempt)
					_, _ = io.Copy(io.Discard, r.Body)
					sent = append(sent, wire.String())
					if tc.status != http.StatusOK {
						w.WriteHeader(tc.status)
						if _, err := fmt.Fprintf(w, `{"error":{"message":%q}}`, wantURL); err != nil {
							t.Errorf("write fixture response: %v", err)
						}
						return
					}
					if tc.echo != "" && attempt == 1 {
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
						if _, err := fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"fixture-call","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"fixture.txt\"}"}}]},"finish_reason":"tool_calls"}]}`); err != nil {
							t.Errorf("write fixture response: %v", err)
						}
					} else {
						if _, err := fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q,"echo":%q},"finish_reason":"stop"}]}`, derived, wantURL); err != nil {
							t.Errorf("write fixture response: %v", err)
						}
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
				if backend == "codex" && tc.echo == "" && tc.calls == 2 {
					ctx = conversation.WithReasoningSummarySink(ctx, func(string) {})
				}
				reply, err := provider.Complete(conversation.WithModelImage(ctx, img), []conversation.Message{
					{Role: "user", Content: "old request"}, {Role: "assistant", Content: "old answer"}, {Role: "user", Content: tc.caption},
				})
				switch {
				case tc.echo == "text":
					require.NoError(t, err)
					require.Equal(t, wantURL, reply)
				case tc.status == http.StatusOK:
					if err != nil || reply != derived {
						t.Fatal("unexpected result for valid visual response")
					}
				default:
					if err == nil || reply != "" || strings.Contains(err.Error(), wantURL) {
						t.Fatal("unexpected visual rejection or raw diagnostic output")
					}
				}
				if tc.echo == "tool" && backend == "codex" {
					require.EqualValues(t, 1, runner.invocations.Load())
				}
				if attempt != tc.calls {
					t.Fatalf("got %d requests, want %d", attempt, tc.calls)
				}
				recorder.Close()
				_, requests := traceAttempts(t, sink.snapshot(), backend+".complete", tc.calls)
				for i, span := range requests {
					require.Equal(t, sent[i], attr(span, traceInput))
					assertNoRawBodies(t, span)
					require.Contains(t, attr(span, traceInput), wantURL)
					require.NotEmpty(t, attr(span, traceOutput))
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
	if _, parts, err := conversation.TakeModelImages(ctx, []conversation.Message{{Role: "user"}}); len(parts) != 0 || err != nil {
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
	// Use a bare base64 value with a nested JSON escape in the tool arguments.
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
		if _, err := fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"fixture-call","type":"function","function":{"name":"read_file","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, args); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	} else {
		if _, err := fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, url); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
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
	require.NoError(t, json.NewDecoder(r.Body).Decode(&wire), "invalid JSON request")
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
	require.NoError(t, json.Unmarshal(messages[current].Content, &parts), "missing visual content array")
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
		require.NoError(t, json.Unmarshal(parts[0].URL, &url), "wrong Chat Completions image wire shape")
		got = url.URL
	}
	require.Equal(t, wantURL, got, "wrong normalized image bytes")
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
	require.NoError(t, png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 16, 16))))
	key := conversation.Key{ChatID: 42}
	_, channels := storetest.Open(t, t.TempDir())
	bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
	images := bound.Images
	id, err := images.Put(t.Context(), &buf)
	require.NoError(t, err)
	encoder := png.Encoder{CompressionLevel: png.NoCompression}
	require.NoError(t, encoder.Encode(&buf, image.NewGray(image.Rect(0, 0, 2048, 1024))))
	largeID, err := images.Put(t.Context(), &buf)
	require.NoError(t, err)
	type budgetProvider interface {
		conversation.Model
		conversation.ImageSummarizer
		SummarizeDailyMemoryWithImages(context.Context, string, []string) (string, error)
	}
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			var calls, size, toolOnCall int
			var reject, reportVision bool
			var progress []string
			core, logs := observer.New(zap.WarnLevel)
			logger := zap.New(core)
			handler := func(w http.ResponseWriter, r *http.Request) {
				calls++
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				size = len(data)
				if reportVision {
					assert.Contains(t, string(data), `"summary":"auto"`)
					if calls == toolOnCall {
						assert.Empty(t, progress)
					} else {
						assert.Equal(t, []string{"before image tool", "get_image"}, progress)
						assert.Contains(t, string(data), "data:image/png;base64,")
					}
				}
				if reject {
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					return
				}
				if calls == toolOnCall {
					args := fmt.Sprintf(`{"image_id":%q}`, id)
					if backend == "codex" {
						if reportVision {
							responseEvent(w, map[string]any{"type": "reasoning", "id": "first", "summary": []map[string]string{{"type": "summary_text", "text": "before image tool"}}}, functionCall("lookup", "get_image", args))
						} else {
							emitCompletion(w, functionCall("lookup", "get_image", args))
						}
					} else {
						if _, err := fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"lookup","type":"function","function":{"name":"get_image","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, args); err != nil {
							t.Errorf("write fixture response: %v", err)
						}
					}
					return
				}
				if backend == "codex" {
					if reportVision {
						responseEvent(w, map[string]any{"type": "reasoning", "id": "second", "summary": []map[string]string{{"type": "summary_text", "text": "after image tool\nsecond line"}}}, followUpTestAnswer("fixture response"))
					} else {
						emitCompletion(w, followUpTestAnswer("fixture response"))
					}
				} else {
					if _, err := fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"fixture response"},"finish_reason":"stop"}]}`); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				}
			}
			var provider budgetProvider
			var setLimit func(int)
			if backend == "codex" {
				p := syntheticCodex(t, false, handler)
				provider = p
				setLimit = func(limit int) { p.WithImageRequestBudget(model.ImageRequestBudget{MaxBytes: limit, Logger: logger}) }
			} else {
				p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					w := httptest.NewRecorder()
					handler(w, r)
					return w.Result(), nil
				})
				provider = p
				setLimit = func(limit int) { p.WithImageRequestBudget(model.ImageRequestBudget{MaxBytes: limit, Logger: logger}) }
			}
			summaryCtx := conversation.WithImageStore(t.Context(), images)
			const text = "Compare <fixture> colors."
			complete := func() (string, error) {
				return provider.Complete(summaryCtx, []conversation.Message{{Role: "user", Content: text, ImageIDs: []string{largeID}}})
			}
			for _, tc := range []struct {
				name string
				call func() (string, error)
			}{
				{"primary", complete},
				{"compaction", func() (string, error) { return provider.SummarizeWithImages(summaryCtx, text, []string{largeID}) }},
				{"daily", func() (string, error) {
					return provider.SummarizeDailyMemoryWithImages(summaryCtx, text, []string{largeID})
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					setLimit(0)
					before := calls
					if _, err := tc.call(); err != nil || calls != before+1 || size <= 2<<20 {
						t.Fatalf("default did not admit a %d-byte image request: %v", size, err)
					}
					exact := size
					setLimit(exact)
					if _, err := tc.call(); err != nil || calls != before+2 || size != exact {
						t.Fatalf("exact limit rejected: %v", err)
					}
					setLimit(exact - 1)
					if tc.name != "primary" {
						if _, err := tc.call(); err != nil || calls != before+3 || size != exact {
							t.Fatalf("summary did not send the same full request: %v", err)
						}
						return
					}
					var overflow *model.LocalImageRequestOverflow
					_, err := tc.call()
					require.ErrorAs(t, err, &overflow)
					require.Equal(t, before+2, calls, "local overflow must not POST")
				})
			}
			t.Run("combined tokens", func(t *testing.T) {
				setLimit(0)
				before := calls
				ctx := summaryCtx
				text := strings.Repeat("123", 196_000)
				one := []conversation.Message{{Role: "user", ImageIDs: []string{largeID}, Content: text}}
				if _, err := provider.Complete(ctx, one); err != nil || calls != before+1 {
					t.Fatalf("one image and text should fit, regardless of Base64 size: %v", err)
				}
				two := append(one, conversation.Message{Role: "user", ImageIDs: []string{largeID}})
				var overflow *model.LocalImageTokenOverflow
				_, err := provider.Complete(ctx, two)
				require.ErrorAs(t, err, &overflow, "both image occurrences must count toward the budget")
				require.Equal(t, before+1, calls, "local overflow must not POST")
				plain := []conversation.Message{{Role: "user", Content: strings.Repeat("雪", 201_000) + " image://" + largeID}}
				if _, err := provider.Complete(ctx, plain); err != nil || calls != before+2 {
					t.Fatalf("combined budget changed text-only provider behavior: %v", err)
				}
			})
			if backend == "codex" {
				t.Run("reasoning around retrieved image", func(t *testing.T) {
					reportVision = true
					defer func() { reportVision = false }()
					setLimit(0)
					toolOnCall = calls + 1
					ctx := conversation.WithReasoningSummarySink(summaryCtx, func(text string) { progress = append(progress, text) })
					ctx = tools.WithActivitySink(ctx, func(name, _ string) { progress = append(progress, name) })
					_, err := provider.Complete(ctx, []conversation.Message{{Role: "user", Content: "Retrieve the fixture."}})
					require.NoError(t, err)
					assert.Equal(t, []string{"before image tool", "get_image", "after image tool\nsecond line"}, progress)
				})
			}
			t.Run("continuation", func(t *testing.T) {
				call := func() error {
					toolOnCall = calls + 1
					_, err := provider.Complete(summaryCtx, []conversation.Message{{Role: "user", Content: "Retrieve the fixture."}})
					return err
				}
				setLimit(0)
				before := calls
				if err := call(); err != nil || calls != before+2 {
					t.Fatalf("tool continuation failed: %v", err)
				}
				exact := size
				setLimit(exact)
				if err := call(); err != nil || calls != before+4 || size != exact {
					t.Fatalf("exact continuation limit rejected: %v", err)
				}
				setLimit(exact - 1)
				var overflow *model.LocalImageRequestOverflow
				require.ErrorAs(t, call(), &overflow)
				require.Equal(t, before+5, calls, "overflowing continuation must not POST")
			})
			t.Run("warning", func(t *testing.T) {
				messages := make([]conversation.Message, 7)
				for i := range messages {
					messages[i] = conversation.Message{Role: "user", Content: "Fixture", ImageIDs: []string{largeID}}
				}
				call := func() error {
					toolOnCall = calls + 1
					_, err := provider.Complete(summaryCtx, messages)
					return err
				}
				before := calls
				setLimit(16 << 20)
				var overflow *model.LocalImageRequestOverflow
				require.ErrorAs(t, call(), &overflow)
				require.Equal(t, before, calls, "rejected candidate must not POST")
				require.Zero(t, logs.Len(), "rejected candidate must not warn")
				setLimit(0)
				if err := call(); err != nil || calls != before+2 {
					t.Fatalf("large image continuation failed: %v", err)
				}
				entries := logs.All()
				if len(entries) != 2 {
					t.Fatalf("expected one warning per large POST, got %d", len(entries))
				}
				for i, entry := range entries {
					fields := entry.ContextMap()
					bytes, ok := fields["serialized_bytes"].(int64)
					if !ok || bytes <= 16<<20 || len(fields) != 3 || fields["operation"] != "model.complete" || fields["image_count"] != int64(len(messages)+i) {
						t.Fatalf("unexpected warning fields: %v", fields)
					}
				}
			})
			toolOnCall = 0
			setLimit(1)
			before := calls
			if _, err := provider.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "image://" + id}}); err != nil || calls != before+1 {
				t.Fatalf("image cap affected text-only request: %v", err)
			}
			setLimit(0)
			reject = true
			var overflow *model.LocalImageRequestOverflow
			if _, err := complete(); err == nil || !strings.Contains(err.Error(), "413") || errors.As(err, &overflow) || calls != before+2 {
				t.Fatalf("HTTP 413 was retried or reported as local: %v", err)
			}
		})
	}
}

func TestExplicitImageInputRefusal(t *testing.T) {
	var fixture bytes.Buffer
	require.NoError(t, png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 8, 8))))
	img, err := vision.Read(bytes.NewReader(fixture.Bytes()))
	require.NoError(t, err)
	accepted := `"code":"unsupported_image_input","type":"invalid_request_error"`
	explicit := `"code":"unsupported_value","message":"Invalid content type. image_url is only supported by certain models."`
	for _, backend := range []string{"openai", "codex"} {
		for _, tc := range []struct {
			name, fields, event        string
			status                     int
			text, trace, summary, want bool
		}{
			{name: "structured without recorder", fields: accepted, status: 400, want: true},
			{name: "structured with capture requested", fields: accepted, status: 422, trace: true, want: true},
			{name: "explicit message", fields: explicit, status: 400, want: true},
			{name: "generic rejection", fields: `"code":"unsupported_value","message":"unsupported request"`, status: 400},
			{name: "invalid image", fields: `"code":"invalid_image_format","message":"This model does not support image input."`, status: 400},
			{name: "conflicting duplicate", fields: `"code":"invalid_image_format",` + accepted, status: 400},
			{name: "text only", fields: accepted, status: 400, text: true},
			{name: "payload too large", fields: accepted, status: 413},
			{name: "auth", fields: accepted, status: 401},
			{name: "quota", fields: `"code":"insufficient_quota","type":"insufficient_quota"`, status: 429},
			{name: "failed stream", fields: accepted, event: "response.failed", trace: true, want: true},
			{name: "error stream", fields: accepted, event: "error", want: true},
			{name: "failed terminal response", fields: accepted, event: "response.done", want: true},
			{name: "quota stream priority", fields: `"code":"usage_limit_reached","type":"image_input_not_supported"`, event: "response.failed"},
			{name: "summary checkpoint", fields: accepted, status: 400, summary: true, want: true},
		} {
			if backend == "openai" && tc.event != "" {
				continue
			}
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				checkTrace := func() {}
				const marker = "private image refusal fixture"
				const suffix = " after image; Bearer synthetic-fixture"
				const credentialField = `"api_key": "sk-fixture-vision"`
				if tc.trace {
					debugCtx, recorder, sink := tracedContext(t, true)
					ctx = debugCtx
					checkTrace = func() {
						recorder.Close()
						_, attempts := traceAttempts(t, sink.snapshot(), backend+".complete", 1)
						span := attempts[0]
						require.Contains(t, attr(span, traceInput), "data:image/")
						require.Contains(t, attr(span, traceOutput), marker)
					}
				}
				calls := 0
				handler := func(w http.ResponseWriter, _ *http.Request) {
					calls++
					payload := fmt.Sprintf(`{%s, "private": %q, %s }`, tc.fields, marker+" "+img.DataURL()+suffix, credentialField)
					// A valid equivalent JSON spelling can escape any slash in
					// the URL. Neither HTTP nor SSE diagnostics may expose it.
					payload = strings.Replace(payload, img.DataURL(), strings.ReplaceAll(img.DataURL(), "/", `\/`), 1)
					if tc.event != "" {
						w.Header().Set("Content-Type", "text/event-stream")
						if tc.event == "error" {
							if _, err := fmt.Fprintf(w, "data: {\"type\":\"error\",\"error\":%s}\n\n", payload); err != nil {
								t.Errorf("write fixture response: %v", err)
							}
						} else {
							if _, err := fmt.Fprintf(w, "data: {\"type\":%q,\"response\":{\"status\":\"failed\",\"error\":%s}}\n\n", tc.event, payload); err != nil {
								t.Errorf("write fixture response: %v", err)
							}
						}
						return
					}
					w.WriteHeader(tc.status)
					if _, err := fmt.Fprintf(w, `{"error":%s}`, payload); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				}
				var provider conversation.Model
				if backend == "codex" {
					provider = syntheticCodex(t, false, handler)
				} else {
					provider = traceOpenAI(t, func(req *http.Request) (*http.Response, error) {
						defer req.Body.Close()
						w := httptest.NewRecorder()
						handler(w, req)
						return w.Result(), nil
					})
				}

				var reply string
				var requestErr error
				if tc.summary {
					key := conversation.Key{ChatID: 42}
					_, channels := storetest.Open(t, t.TempDir())
					bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
					db, images := bound.History, bound.Images
					id, err := images.Put(ctx, bytes.NewReader(fixture.Bytes()))
					require.NoError(t, err)
					turn, err := db.BeginImageTurn(ctx, key, "Fixture caption", "", []string{id})
					require.NoError(t, err)
					require.NoError(t, db.FinishTurn(ctx, key, turn, "fixture reply"))
					_, requestErr = conversation.New(provider, db, key).Compact(conversation.WithImageStore(ctx, images))
					state, err := db.LoadContext(ctx, key)
					if err != nil || state.ThroughID != 0 || state.LastID != turn || state.Summary != "" || !errors.Is(requestErr, conversation.ErrCompaction) {
						t.Fatalf("failed image summary changed history: %+v, %v", state, requestErr)
					}
				} else {
					if !tc.text {
						ctx = conversation.WithModelImage(ctx, img)
					}
					reply, requestErr = provider.Complete(ctx, []conversation.Message{{Role: "user", Content: "Fixture caption"}})
				}
				var refusal *model.ImageInputUnsupportedError
				if requestErr == nil || reply != "" || errors.As(requestErr, &refusal) != tc.want ||
					(tc.want && refusal.Summary != tc.summary) || calls != 1 ||
					strings.Contains(requestErr.Error(), img.DataURL()) {
					t.Fatalf("wrong refusal handling: %v, requests %d", requestErr, calls)
				}
				want := fmt.Sprintf(`"private": %q, %s`, marker+" [inline image omitted]"+suffix, credentialField)
				require.ErrorContains(t, requestErr, want)
				if backend == "codex" && tc.name == "quota stream priority" && !errors.Is(requestErr, ErrQuota) {
					t.Fatal("image refusal displaced quota classification")
				}
				checkTrace()
			})
		}
	}
}

func TestOpenAIImageRefusalReadTimesOutWithoutTracing(t *testing.T) {
	var fixture bytes.Buffer
	require.NoError(t, png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 8, 8))))
	img, err := vision.Read(&fixture)
	require.NoError(t, err)
	var readErr error
	p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(traceBodyReader(func([]byte) (int, error) {
			<-r.Context().Done()
			readErr = context.Cause(r.Context())
			return 0, readErr
		}))}, nil
	})
	ctx, cancel := context.WithTimeout(conversation.WithModelImage(t.Context(), img), 3*time.Second)
	defer cancel()
	_, err = p.Complete(ctx, []conversation.Message{{Role: "user", Content: "Fixture photo"}})
	if !errors.Is(readErr, context.DeadlineExceeded) || ctx.Err() != nil || err == nil || err.Error() != "model HTTP status 400: provider diagnostic omitted (incomplete read)" {
		t.Fatalf("image error read did not use the short independent deadline: request=%v, read=%v, caller=%v", err, readErr, ctx.Err())
	}
}

func TestUnknownImageTokenRuleAppliesToChat(t *testing.T) {
	var fixture bytes.Buffer
	require.NoError(t, png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 512, 512))))
	img, err := vision.Read(bytes.NewReader(fixture.Bytes()))
	require.NoError(t, err)
	type providerWithSummary interface {
		conversation.Model
		conversation.ImageSummarizer
		SummarizeDailyMemoryWithImages(context.Context, string, []string) (string, error)
	}
	for _, tc := range []struct{ backend, name string }{
		{"openai", "undocumented-vision-fixture"},
		{"openai", "gpt-6.1-terra"},
		{"openai", "gpt-6.1-sol"},
		{"openai", "gpt-6-sol"},
		{"openai", "gpt-6-luna"},
		{"codex", "undocumented-vision-fixture"},
	} {
		t.Run(tc.backend+"/"+tc.name, func(t *testing.T) {
			backend, name := tc.backend, tc.name
			key := conversation.Key{ChatID: 42}
			_, channels := storetest.Open(t, t.TempDir())
			bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
			images := bound.Images
			id, err := images.Put(t.Context(), bytes.NewReader(fixture.Bytes()))
			require.NoError(t, err)
			calls, toolAt := 0, 0
			handler := func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					body, err := io.ReadAll(r.Body)
					if !assert.NoError(t, err) {
						return
					}
					assert.True(t, bytes.Contains(body, []byte(fmt.Sprintf(`%q`, img.DataURL()))), "request must carry the original normalized image")
				}
				if calls == toolAt {
					args := fmt.Sprintf(`{"image_id":%q}`, id)
					if backend == "codex" {
						emitCompletion(w, functionCall("lookup", "get_image", args))
					} else {
						if _, err := fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"lookup","type":"function","function":{"name":"get_image","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, args); err != nil {
							t.Errorf("write fixture response: %v", err)
						}
					}
					return
				}
				if backend == "codex" {
					if calls >= 6 {
						_, _ = fmt.Fprint(w, reasoningFrames)
					}
					emitCompletion(w, followUpTestAnswer("fixture answer"))
				} else {
					if _, err := fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"fixture answer"},"finish_reason":"stop"}]}`); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				}
			}
			var provider providerWithSummary
			var setBudget func(model.ImageRequestBudget)
			if backend == "codex" {
				p := syntheticCodex(t, false, handler)
				p.name = name
				provider = p
				setBudget = func(budget model.ImageRequestBudget) { p.WithImageRequestBudget(budget) }
			} else {
				p, err := model.NewOpenAI("https://fixture.invalid", name, "fixture-key", "", &http.Client{Transport: summaryTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					w := httptest.NewRecorder()
					handler(w, req)
					return w.Result(), nil
				})})
				require.NoError(t, err)
				provider = p
				setBudget = func(budget model.ImageRequestBudget) { p.WithImageRequestBudget(budget) }
			}
			ctx := conversation.WithImageStore(t.Context(), images)
			messages := []conversation.Message{{Role: "user", Content: "Fixture reference image://literal.png"}}
			imageCtx := conversation.WithModelImage(ctx, img)
			_, err = provider.Complete(imageCtx, messages)
			require.NoError(t, err)
			require.Equal(t, 1, calls, "default fallback must send the image request")
			setBudget(model.ImageRequestBudget{MaxBytes: len(img.DataURL())})
			_, err = provider.Complete(imageCtx, messages)
			var byteOverflow *model.LocalImageRequestOverflow
			require.ErrorAs(t, err, &byteOverflow)
			require.Equal(t, 1, calls, "local byte overflow must not POST")
			setBudget(model.ImageRequestBudget{})
			_, err = provider.Complete(ctx, messages)
			require.NoError(t, err)
			require.Equal(t, 2, calls, "unknown text model must still send ordinary requests")

			setBudget(model.ImageRequestBudget{UnknownModelTokensPerImage: 100_000})
			_, err = provider.Complete(imageCtx, messages)
			require.NoError(t, err)
			require.Equal(t, 3, calls, "explicit estimate should allow one image")
			two := []conversation.Message{{Role: "user", ImageIDs: []string{id, id}}}
			var overflow *model.LocalImageTokenOverflow
			if _, err := provider.Complete(ctx, two); !errors.As(err, &overflow) || calls != 3 {
				t.Fatalf("duplicate parts did not each consume the explicit estimate: %v", err)
			}
			setBudget(model.ImageRequestBudget{})
			toolAt = 4
			if _, err := provider.Complete(ctx, messages); err != nil || calls != 5 {
				t.Fatalf("get_image continuation did not use the fallback: %v", err)
			}
			if got, err := provider.SummarizeWithImages(ctx, "Compact this", []string{id}); err != nil || got != "fixture answer" || calls != 6 {
				t.Fatalf("compaction failed without an image estimate: %q, %v", got, err)
			}
			if got, err := provider.SummarizeDailyMemoryWithImages(ctx, "Extract this", []string{id}); err != nil || got != "fixture answer" || calls != 7 {
				t.Fatalf("daily extraction failed without an image estimate: %q, %v", got, err)
			}
			setBudget(model.ImageRequestBudget{ChatTokenBudget: 400_000, UnknownModelTokensPerImage: 249_000})
			_, err = provider.Complete(imageCtx, messages)
			require.NoError(t, err)
			require.Equal(t, 8, calls, "a roughly 250k image request should reach the upstream")
			_, err = provider.Complete(ctx, two)
			require.ErrorAs(t, err, &overflow)
			require.Equal(t, 8, calls, "a request exceeding 400k should be rejected locally")
		})
	}
}

func TestCodexImageEstimateModel(t *testing.T) {
	for _, profile := range []struct{ alias, parent string }{
		{"gpt-6.1-terra", "gpt-5.6-terra"},
		{"gpt-6.1-sol", "gpt-5.6-sol"},
		{"gpt-6-sol", "gpt-5.6-sol"},
		{"gpt-6-luna", "gpt-5.6-luna"},
	} {
		t.Run(profile.alias, func(t *testing.T) {
			name := imageEstimateModel(profile.alias)
			if name != profile.parent {
				t.Fatalf("estimate profile = %q, want %q", name, profile.parent)
			}
			for _, tc := range []struct {
				detail       string
				w, h, tokens int
				wantErr      error
			}{
				{"low", 4096, 512, 39, nil},
				{"high", 4096, 512, 615, nil},
				{"auto", 4096, 512, 2458, nil},
				{"", 32, 33, 3, nil},
				{"original", 8192, 8192, 0, vision.ErrExcessImagePatches},
				{"invalid", 128, 64, 0, vision.ErrUnsupportedDetail},
			} {
				got, err := vision.EstimateTokens(name, tc.detail, tc.w, tc.h)
				if got != tc.tokens || !errors.Is(err, tc.wantErr) {
					t.Errorf("%q %dx%d: got %d, %v; want %d, %v", tc.detail, tc.w, tc.h, got, err, tc.tokens, tc.wantErr)
				}
			}
			for _, variant := range []string{
				strings.ToUpper(profile.alias), profile.alias + "-preview", "codex-" + profile.alias,
			} {
				if got := imageEstimateModel(variant); got != variant {
					t.Errorf("variant %q mapped to %q", variant, got)
				}
			}
		})
	}
	for _, name := range []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-4o", "unknown"} {
		if got := imageEstimateModel(name); got != name {
			t.Errorf("%q mapped to %q", name, got)
		}
	}
}

func TestCodexImageEstimateAliasesOnWire(t *testing.T) {
	var fixture bytes.Buffer
	require.NoError(t, png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 64, 32))))
	ctx := t.Context()
	key := conversation.Key{ChatID: 42}
	_, channels := storetest.Open(t, t.TempDir())
	bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
	images := bound.Images
	id, err := images.Put(ctx, bytes.NewReader(fixture.Bytes()))
	require.NoError(t, err)
	img, err := vision.Read(bytes.NewReader(fixture.Bytes()))
	require.NoError(t, err)
	ctx = conversation.WithImageStore(ctx, images)
	for _, tc := range []struct{ name, operation string }{
		{"gpt-6.1-terra", "chat"},
		{"gpt-6.1-sol", "chat"},
		{"gpt-6-sol", "chat"},
		{"gpt-6-luna", "chat"},
		{"gpt-6-luna", "compaction"},
		{"gpt-6-luna", "daily memory"},
	} {
		t.Run(tc.name+"/"+tc.operation, func(t *testing.T) {
			calls := 0
			p := syntheticCodex(t, false, func(w http.ResponseWriter, r *http.Request) {
				calls++
				var req struct {
					Model string
					Input []inputItem
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				if req.Model != tc.name {
					t.Errorf("wire model = %q, want %q", req.Model, tc.name)
				}
				count := 0
				for _, item := range req.Input {
					for _, part := range item.Content {
						if part["type"] == "input_image" {
							count++
							if part["image_url"] != img.ForModel().DataURL() || part["detail"] != "auto" {
								t.Error("native image payload or detail changed")
							}
						}
					}
				}
				assert.Equal(t, 1, count, "native image count = %d, want 1", count)
				emitCompletion(w, followUpTestAnswer("fixture answer"))
			})
			p.name = tc.name
			p.WithImageRequestBudget(model.ImageRequestBudget{})
			var err error
			switch tc.operation {
			case "chat":
				_, err = p.Complete(ctx, []conversation.Message{{Role: "user", Content: "Describe this", ImageIDs: []string{id}}})
			case "compaction":
				_, err = p.SummarizeWithImages(ctx, "Compact this", []string{id})
			case "daily memory":
				_, err = p.SummarizeDailyMemoryWithImages(ctx, "Extract this", []string{id})
			}
			if err != nil || calls != 1 {
				t.Fatalf("request with fixed fallback disabled: calls = %d, err = %v", calls, err)
			}
		})
	}
}
