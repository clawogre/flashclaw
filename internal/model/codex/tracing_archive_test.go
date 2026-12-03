package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

type traceBodyReader func([]byte) (int, error)

func (f traceBodyReader) Read(b []byte) (int, error) { return f(b) }

func traceOpenAI(t *testing.T, transport summaryTransport) *model.OpenAI {
	t.Helper()
	p, err := model.NewOpenAI("https://upstream.invalid", "gpt-6.2-astra", testAPIKey, "fixture system", &http.Client{Transport: transport})
	require.NoError(t, err)
	return p
}

func TestTraceOpenAIHTTPError(t *testing.T) {
	for _, mode := range []string{"disabled", "json", "invalid JSON", "slow body"} {
		t.Run(mode, func(t *testing.T) {
			enabled := mode != "disabled"
			ctx, recorder, sink := tracedContext(t, enabled)
			read := false
			p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				body := strings.NewReader(fmt.Sprintf(`{"error":{"message":%q,"headers":{"X-Any":"header-only-marker"}}}`, "busy "+testAPIKey))
				if mode == "invalid JSON" {
					body.Reset("fixture non-JSON error " + testAPIKey)
				}
				return &http.Response{StatusCode: 429, Body: io.NopCloser(traceBodyReader(func(b []byte) (int, error) {
					read = true
					if mode == "slow body" {
						<-r.Context().Done()
						return 0, r.Context().Err()
					}
					return body.Read(b)
				}))}, nil
			})
			if _, err := p.Complete(ctx, nil); err == nil || !strings.HasPrefix(err.Error(), "model HTTP status 429: ") || strings.Contains(err.Error(), testAPIKey) {
				t.Fatalf("model error = %v", err)
			}
			recorder.Close()
			spans := sink.snapshot()
			if !enabled {
				if !read || len(spans) != 0 {
					t.Fatal("disabled tracing changed the error path")
				}
				return
			}
			_, attempts := traceAttempts(t, spans, "openai.complete", 1)
			g := attempts[0]
			if attr(g, traceMetadata+"http_status") != "429" || attr(g, traceMetadata+"failure_phase") != "http_status" {
				t.Fatal("missing error status or phase")
			}
			if mode == "json" && !strings.Contains(attr(g, traceOutput), "busy [REDACTED]") {
				t.Fatal("non-200 JSON was not captured and redacted")
			}
			if mode == "invalid JSON" && (attr(g, traceMetadata+"output_loss") != "invalid_json" || attr(g, traceOutput) != "") {
				t.Fatal("invalid error body was not safely omitted")
			}
			if mode == "slow body" && (attr(g, traceMetadata+"failure_reason") != "timeout" || attr(g, traceMetadata+"output_loss") != "read_error") {
				t.Fatal("timed-out error body was not accounted for")
			}
		})
	}
}

func TestTraceTransportInterruptions(t *testing.T) {
	for _, tc := range []struct {
		reason string
		err    error
	}{{"timeout", os.ErrDeadlineExceeded}, {"canceled", context.Canceled}} {
		t.Run("chat "+tc.reason, func(t *testing.T) {
			ctx, recorder, sink := tracedContext(t, true)
			p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				if tc.reason == "timeout" {
					return nil, tc.err
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(tc.err))}, nil
			})
			if _, err := p.Complete(ctx, nil); err == nil || strings.Contains(err.Error(), tc.err.Error()) {
				t.Fatalf("unexpected model error %v", err)
			}
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "openai.complete", 1)
			if attr(attempts[0], traceMetadata+"failure_reason") != tc.reason {
				t.Fatal("chat transport interruption was not recorded")
			}
		})
		t.Run("SSE "+tc.reason, func(t *testing.T) {
			ctx, recorder, sink := tracedContext(t, true)
			p := syntheticCodex(t, false, nil)
			p.inference.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				partial := strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"fixture partial\"}\n\n")
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(io.MultiReader(partial, iotest.ErrReader(tc.err)))}, nil
			})
			if _, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}}); err == nil {
				t.Fatal("interrupted SSE stream succeeded")
			}
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
			if attr(attempts[0], traceMetadata+"failure_reason") != tc.reason || attr(attempts[0], traceMetadata+"failure_phase") != "stream" ||
				!strings.Contains(attr(attempts[0], traceOutput), "fixture partial") {
				t.Fatal("SSE interruption or parsed partial output was lost")
			}
		})
	}
}

func traceArchiveDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func readArchivedTrace(t *testing.T, dir, side string, span *tracepb.Span) []byte {
	t.Helper()
	ref := fmt.Sprintf("%x-%x-%s.json", span.TraceId, span.SpanId, side)
	if attr(span, traceMetadata+side+"_archive_ref") != ref || attr(span, "langfuse.observation."+side) != "" {
		t.Fatal("missing private archive reference or oversized payload exported inline")
	}
	path := filepath.Join(dir, ref)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatalf("archive file was not created privately: %v", err)
	}
	body, err := os.ReadFile(path)
	if err != nil || !json.Valid(body) || attr(span, traceMetadata+side+"_archive_sha256") != fmt.Sprintf("%x", sha256.Sum256(body)) {
		t.Fatal("missing valid archive or mismatched digest")
	}
	for _, secret := range []string{testAPIKey, testRefresh, testSecretKey, "embedded-test-password"} {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatal("archive retained a fixture credential")
		}
	}
	return body
}

func TestTraceArchivesOversizedChatPayloads(t *testing.T) {
	dir := traceArchiveDir(t)
	ctx, recorder, sink := tracedContextWithArchive(t, true, dir, t.TempDir())
	large := strings.Repeat("z", tracing.PayloadLimit)
	p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		body := fmt.Sprintf(`{"error":{"message":%q,"detail":%q}}`, "large fixture output "+testAPIKey, large)
		return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	_, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "large fixture input " + testSecretKey + large}})
	if err == nil || err.Error() != "model HTTP status 429: provider diagnostic omitted (size limit)" {
		t.Fatalf("model error = %v", err)
	}
	recorder.Close()
	_, attempts := traceAttempts(t, sink.snapshot(), "openai.complete", 1)
	for side, marker := range map[string]string{"input": "large fixture input", "output": "large fixture output"} {
		data := readArchivedTrace(t, dir, side, attempts[0])
		if len(data) <= tracing.PayloadLimit || !bytes.Contains(data, []byte(marker)) ||
			attr(attempts[0], traceMetadata+side+"_loss") != "" {
			t.Fatal("oversized content was not retained")
		}
	}
}

func TestTraceArchivesCodexFinishedItemsAfterDeltaOverflow(t *testing.T) {
	dir := traceArchiveDir(t)
	ctx, recorder, sink := tracedContextWithArchive(t, true, dir, t.TempDir())
	p := syntheticCodex(t, false, func(w http.ResponseWriter, _ *http.Request) {
		for range 10 {
			sse(w, map[string]any{"type": "response.function_call_arguments.delta", "item_id": "draft",
				"delta": strings.Repeat("p", 480<<10)})
		}
		sse(w, map[string]any{"type": "response.reasoning_summary_text.done", "item_id": "standalone",
			"text": "standalone completed part " + strings.Repeat("s", 300<<10)})
		for i := range 3 {
			sse(w, map[string]any{"type": "response.output_item.done", "output_index": i,
				"item": map[string]any{"type": "reasoning", "id": fmt.Sprintf("finished-%d", i),
					"summary":           []map[string]string{{"type": "summary_text", "text": fmt.Sprintf("summary fixture %d %s", i, strings.Repeat("s", 400<<10))}},
					"encrypted_content": testRefresh}})
		}
		responseEvent(w, followUpTestAnswer("fixture final text"))
	})
	text, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
	if err != nil || text != "fixture final text" {
		t.Fatalf("reply = %q, err = %v", text, err)
	}
	recorder.Close()
	_, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
	data := readArchivedTrace(t, dir, "output", attempts[0])
	for i := range 3 {
		if !bytes.Contains(data, []byte(fmt.Sprintf("summary fixture %d", i))) {
			t.Fatal("finished item was lost after earlier delta overflow")
		}
	}
	if !bytes.Contains(data, []byte("standalone completed part")) || attr(attempts[0], traceMetadata+"output_loss") != "stream_capture_limit" {
		t.Fatal("completed part or explicit delta overflow was lost")
	}
}

func TestTraceArchiveUnavailableAndPayloadLimit(t *testing.T) {
	for _, tc := range []struct {
		name, loss  string
		mode        os.FileMode
		size        int
		foreignFile bool
	}{
		{"invalid directory", "archive_invalid", 0755, tracing.PayloadLimit, false},
		{"archive write refused", "archive_invalid", 0700, tracing.PayloadLimit, true},
		{"over hard limit", "archive_payload_limit", 0700, 4 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := traceArchiveDir(t)
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatal(err)
			}
			if tc.foreignFile {
				if err := os.WriteFile(filepath.Join(dir, "unrelated-fixture"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, recorder, sink := tracedContextWithArchive(t, true, dir, t.TempDir())
			p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
					`{"choices":[{"message":{"role":"assistant","content":"fixture reply"}}]}`))}, nil
			})
			if reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: strings.Repeat("z", tc.size)}}); err != nil || reply != "fixture reply" {
				t.Fatalf("archive failure affected model reply: %v", err)
			}
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "openai.complete", 1)
			g := attempts[0]
			if attr(g, traceMetadata+"input_loss") != tc.loss || attr(g, traceMetadata+"input_archive_ref") != "" || attr(g, traceInput) != "" {
				t.Fatal("missing explicit loss or published a reference for an unavailable archive")
			}
		})
	}
}
