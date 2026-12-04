package codex

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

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
				body := strings.NewReader(fmt.Sprintf(`{"error":{"message":%q}}`, "busy "+testAPIKey))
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
			want := fmt.Sprintf(`{"error":{"message":%q}}`, "busy "+testAPIKey)
			switch mode {
			case "invalid JSON":
				want = "fixture non-JSON error " + testAPIKey
			case "slow body":
				want = "provider diagnostic omitted (incomplete read)"
			}
			_, err := p.Complete(ctx, nil)
			require.EqualError(t, err, "model HTTP status 429: "+want)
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
			if mode == "json" && !strings.Contains(traceOutputText(t, g), "busy "+testAPIKey) {
				t.Fatal("non-200 JSON was not captured verbatim")
			}
			if mode == "invalid JSON" && traceOutputText(t, g) != "fixture non-JSON error "+testAPIKey {
				t.Fatal("non-JSON error body was not captured")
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
					return nil, fmt.Errorf("transport fixture %s: %w", r.Header.Get("Authorization"), context.DeadlineExceeded)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(tc.err))}, nil
			})
			if _, err := p.Complete(ctx, nil); err == nil || strings.Contains(err.Error(), tc.err.Error()) || strings.Contains(err.Error(), testAPIKey) {
				t.Fatalf("unexpected model error %v", err)
			}
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "openai.complete", 1)
			if attr(attempts[0], traceMetadata+"failure_reason") != tc.reason {
				t.Fatal("chat transport interruption was not recorded")
			}
		})
		t.Run("SSE "+tc.reason, func(t *testing.T) {
			ctx, recorder, sink := tracedContextWithRaw(t, true, true)
			p := syntheticCodex(t, false, nil)
			const wire = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"fixture partial\"}\n\n"
			p.inference.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				partial := strings.NewReader(wire)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(io.MultiReader(partial, iotest.ErrReader(tc.err)))}, nil
			})
			if _, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}}); err == nil {
				t.Fatal("interrupted SSE stream succeeded")
			}
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
			require.Equal(t, "read_error", attr(attempts[0], traceMetadata+"output_loss"))
			require.Equal(t, []byte(wire), decodeRawBody(t, attr(attempts[0], traceMetadata+"raw_response_gzip_base64")))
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
	require.NoError(t, os.Chmod(dir, 0700))
	return dir
}

func TestTraceOversizeDoesNotUseArchive(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		raw        bool
	}{
		{"ordinary input limit", "preview input", false},
		{"ordinary output wrapper limit", "output wrapper", false},
		{"raw response limit with opt-in", "encoded binary response", true},
		{"binary response with default capture", "encoded binary response", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := traceArchiveDir(t)
			ctx, recorder, sink := tracedContextWithOptions(t, true, tc.raw, dir, t.TempDir())
			input := "fixture request"
			body := `{"choices":[{"message":{"role":"assistant","content":"fixture answer"}}]}`
			status := http.StatusOK
			switch tc.mode {
			case "preview input":
				input = strings.Repeat("z", tracing.PayloadLimit)
			case "output wrapper":
				body = strings.Repeat("\t", tracing.PayloadLimit/2) + body
			case "encoded binary response":
				noise := make([]byte, tracing.PayloadLimit*7/8)
				_, _ = rand.NewChaCha8([32]byte{1}).Read(noise)
				require.Less(t, len(noise), tracing.PayloadLimit)
				require.Greater(t, rawEncodedSize(t, noise), tracing.PayloadLimit)
				body = string(noise)
				status = http.StatusBadRequest
			}
			p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: input}})
			if status == http.StatusOK {
				require.NoError(t, err)
				require.Equal(t, "fixture answer", reply)
			} else {
				require.ErrorContains(t, err, "model HTTP status 400")
			}
			recorder.Close()
			if tc.mode == "encoded binary response" && !tc.raw {
				_, attempts := traceAttempts(t, sink.snapshot(), "openai.complete", 1)
				assertNoRawBodies(t, attempts[0])
				require.Contains(t, attr(attempts[0], traceInput), input)
				require.Equal(t, "[Response bytes are not UTF-8. Raw body capture is disabled.]", traceOutputText(t, attempts[0]))
			} else {
				traceAttempts(t, sink.snapshot(), "openai.complete", 0)
			}
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

func rawEncodedSize(t *testing.T, body []byte) int {
	t.Helper()
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	require.NoError(t, err)
	_, err = writer.Write(body)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return base64.StdEncoding.EncodedLen(compressed.Len())
}

func TestTraceRawRequestSizeLimit(t *testing.T) {
	// Use a broad, JSON-safe alphabet so the request remains large after gzip.
	var alphabet []byte
	for ch := byte(' '); ch <= '~'; ch++ {
		if !strings.ContainsRune(`"\<>&`, rune(ch)) {
			alphabet = append(alphabet, ch)
		}
	}
	random := rand.New(rand.NewChaCha8([32]byte{2}))
	input := make([]byte, tracing.PayloadLimit-4096)
	for i := range input {
		input[i] = alphabet[random.IntN(len(alphabet))]
	}
	const response = `{"choices":[{"message":{"role":"assistant","content":"fixture answer"}}]}`
	for _, tc := range []struct {
		name string
		raw  bool
		want int
	}{
		{"raw disabled", false, 1},
		{"raw enabled", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, recorder, sink := tracedContextWithRaw(t, true, tc.raw)
			var sent []byte
			p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var err error
				sent, err = io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(response)),
					Body: io.NopCloser(strings.NewReader(response))}, nil
			})
			reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: string(input)}})
			require.NoError(t, err)
			require.Equal(t, "fixture answer", reply)
			require.LessOrEqual(t, len(sent), tracing.PayloadLimit)
			require.Greater(t, rawEncodedSize(t, sent), tracing.PayloadLimit)
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "openai.complete", tc.want)
			if tc.want != 0 {
				require.Equal(t, string(sent), attr(attempts[0], traceInput))
				require.Equal(t, response, traceOutputText(t, attempts[0]))
				assertNoRawBodies(t, attempts[0])
			}
		})
	}
}

func TestTraceAcceptsCompressibleRequestAboveFormerBase64Limit(t *testing.T) {
	ctx, recorder, sink := tracedContextWithRaw(t, true, true)
	var sent []byte
	p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		sent = body
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"choices":[{"message":{"role":"assistant","content":"fixture answer"}}]}`))}, nil
	})
	input := strings.Repeat("z", tracing.PayloadLimit*7/8)
	reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: input}})
	require.NoError(t, err)
	require.Equal(t, "fixture answer", reply)
	require.Less(t, len(sent), tracing.PayloadLimit)
	require.Greater(t, base64.StdEncoding.EncodedLen(len(sent)), tracing.PayloadLimit)
	recorder.Close()
	_, attempts := traceAttempts(t, sink.snapshot(), "openai.complete", 1)
	assertRawRequest(t, attempts[0], string(sent))
	field := attr(attempts[0], traceMetadata+"raw_request_gzip_base64")
	require.Less(t, len(field), base64.StdEncoding.EncodedLen(len(sent)))
}

func TestTraceOpenAIEmptyAbsentAndBinaryOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  bool
		wire []byte
	}{
		{"absent", false, nil},
		{"empty", false, nil},
		{"binary", true, []byte{0xff, 0x00, '\r', '\n'}},
		{"JSON with image URL", true, []byte(" \r\n" + `{"error":{"message":"fixture image data:image/png;base64,AAECAw=="}}` + "\r\n")},
		{"ordinary JSON", true, []byte(" \r\n" + `{"error":{"message":"fixture error"}}` + "\r\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, recorder, sink := tracedContextWithRaw(t, true, tc.raw)
			var sent []byte
			p := traceOpenAI(t, func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var err error
				sent, err = io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				if tc.name == "absent" {
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{StatusCode: http.StatusBadRequest, ContentLength: int64(len(tc.wire)),
					Body: io.NopCloser(bytes.NewReader(tc.wire))}, nil
			})
			_, err := p.Complete(ctx, nil)
			require.Error(t, err)
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "openai.complete", 1)
			generation := attempts[0]
			if tc.raw {
				assertRawRequest(t, generation, string(sent))
			} else {
				assertNoRawBodies(t, generation)
			}
			switch tc.name {
			case "absent":
				require.Empty(t, attr(generation, traceOutput))
			case "empty":
				require.Equal(t, `""`, attr(generation, traceOutput))
			case "ordinary JSON":
				require.Empty(t, attr(generation, traceMetadata+"raw_response_gzip_base64"))
				require.Equal(t, string(tc.wire), traceOutputText(t, generation))
			case "binary":
				require.Equal(t, tc.wire, decodeRawBody(t, attr(generation, traceMetadata+"raw_response_gzip_base64")))
				require.Equal(t, "[Response bytes are not UTF-8. See raw_response_gzip_base64.]", traceOutputText(t, generation))
			case "JSON with image URL":
				require.Equal(t, tc.wire, decodeRawBody(t, attr(generation, traceMetadata+"raw_response_gzip_base64")))
				require.Equal(t, string(tc.wire), traceOutputText(t, generation))
			}
		})
	}
}
