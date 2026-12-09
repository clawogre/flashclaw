package tracing

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/config"
)

func TestTracingOutputs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		outputs     []string
		capture     bool
		keys        bool
		local, otlp bool
		errorField  string
	}{
		{name: "off", outputs: []string{"local", "langfuse"}},
		{name: "local", capture: true, outputs: []string{"local"}, local: true},
		{name: "legacy", capture: true, keys: true, otlp: true},
		{name: "explicit langfuse", capture: true, keys: true, outputs: []string{"langfuse"}, otlp: true},
		{name: "both", capture: true, keys: true, outputs: []string{"local", "langfuse"}, local: true, otlp: true},
		{name: "legacy missing keys", capture: true, errorField: "tracing.public_key"},
		{name: "paired missing keys", capture: true, outputs: []string{"local", "langfuse"}, errorField: "tracing.public_key"},
		{name: "empty", capture: true, outputs: []string{}, errorField: "tracing.outputs"},
		{name: "unknown", capture: true, outputs: []string{"fixture"}, errorField: "tracing.outputs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			temp, workspace := t.TempDir(), t.TempDir()
			t.Setenv("TMPDIR", temp)
			cfg := config.Tracing{CaptureContent: tc.capture, Outputs: tc.outputs}
			if tc.keys {
				cfg.PublicKey, cfg.SecretKey = "fixture-public", "fixture-secret"
			}
			if tc.local && !tc.otlp {
				cfg.Endpoint = "invalid and unused"
			}
			spans := make(chan *tracepb.Span, 8)
			r, err := New(cfg, workspace, nil, &http.Client{Transport: collectLocalTestSpans(spans)})
			if tc.errorField != "" {
				require.ErrorContains(t, err, tc.errorField)
				assert.Nil(t, r)
				assert.NoDirExists(t, filepath.Join(temp, "flashclaw-traces"))
				return
			}
			require.NoError(t, err)
			t.Cleanup(r.Close)
			ctx, turn := StartTurn(r.Context(t.Context()), "fixture.turn", "turn_fixture-1")
			traceID := TurnTraceID(ctx)
			if tc.capture {
				require.NotNil(t, turn)
				for i := range 2 {
					g := StartGeneration(ctx, "openai-compatible", "model.complete", "fixture", []byte(`{"messages":[]}`))
					if i == 0 {
						g.End("request", "transport_error")
					} else {
						g.End("", "")
					}
				}
				turn.End(nil)
			} else {
				assert.Nil(t, r)
				assert.Nil(t, turn)
			}
			r.Close()
			if !tc.otlp {
				assert.Empty(t, spans)
				assert.NoDirExists(t, filepath.Join(workspace, "data", "queue"))
			}
			if !tc.local {
				assert.NoDirExists(t, filepath.Join(temp, "flashclaw-traces"))
			}
			var events []localEvent
			if tc.local {
				path := localTestPath(t, temp, "turn_fixture-1", traceID)
				events = readLocalEvents(t, path)
				require.Len(t, events, 4)
				assert.Equal(t, "turn.start", events[0]["type"])
				assert.Equal(t, "generation.end", events[1]["type"])
				assert.Equal(t, "generation.end", events[2]["type"])
				assert.Equal(t, "turn.end", events[3]["type"])
				assert.Equal(t, "transport_error", events[1]["failure_reason"])
				assert.Equal(t, "no_response", events[1]["output_loss"])
				assert.NotContains(t, events[1], "output")
				assert.Equal(t, "ok", events[3]["status"])
			}
			if tc.otlp {
				require.Len(t, spans, 3)
				for i := range 2 {
					span := <-spans
					assert.Equal(t, traceID, hex.EncodeToString(span.TraceId))
					if tc.local {
						assert.Equal(t, events[i+1]["span_id"], hex.EncodeToString(span.SpanId))
						assert.Equal(t, events[0]["span_id"], hex.EncodeToString(span.ParentSpanId))
						assert.EqualValues(t, i+1, events[i+1]["attempt"])
						var attempt string
						for _, attr := range span.Attributes {
							if attr.Key == metadata+"attempt" {
								attempt = attr.Value.GetStringValue()
							}
						}
						assert.Equal(t, strconv.Itoa(i+1), attempt)
					}
				}
				root := <-spans
				assert.Equal(t, traceID, hex.EncodeToString(root.TraceId))
				if tc.local {
					assert.Equal(t, events[0]["span_id"], hex.EncodeToString(root.SpanId))
				}
			}
		})
	}
}

func collectLocalTestSpans(spans chan<- *tracepb.Span) exportTransport {
	return func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		z, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		body, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		var packet collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &packet); err != nil {
			return nil, err
		}
		for _, resource := range packet.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					spans <- span
				}
			}
		}
		return httptest.NewRecorder().Result(), nil
	}
}

func localTestPath(t *testing.T, temp, turnID, traceID string) string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(temp, "flashclaw-traces", "*", "*", turnID+"."+traceID+".jsonl"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	return paths[0]
}

func readLocalEvents(t *testing.T, path string) []localEvent {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, bytes.HasSuffix(body, []byte("\n")))
	var events []localEvent
	for row := range bytes.SplitSeq(bytes.TrimSuffix(body, []byte("\n")), []byte("\n")) {
		var event localEvent
		require.NoError(t, json.Unmarshal(row, &event))
		assert.EqualValues(t, 1, event["v"])
		events = append(events, event)
	}
	return events
}

func TestLocalTraceRecreatesDeletedDirectories(t *testing.T) {
	for _, name := range []string{"instance", "private parent", "untrusted replacement"} {
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			core, logs := observer.New(zap.InfoLevel)
			r, err := New(config.Tracing{CaptureContent: true, Outputs: []string{"local"}}, t.TempDir(), zap.New(core), nil)
			require.NoError(t, err)
			t.Cleanup(r.Close)
			writeTurn := func(id string) string {
				ctx, turn := StartTurn(r.Context(t.Context()), "fixture.turn", id)
				StartGeneration(ctx, "fixture", "model.complete", "fixture", nil).End("", "")
				turn.End(nil)
				return TurnTraceID(ctx)
			}
			checkTurn := func(path string) {
				var types []any
				for _, event := range readLocalEvents(t, path) {
					types = append(types, event["type"])
				}
				require.Equal(t, []any{"turn.start", "generation.end", "turn.end"}, types)
			}

			firstID := writeTurn("first")
			require.Eventually(t, func() bool {
				matches, _ := filepath.Glob(filepath.Join(temp, "flashclaw-traces", "*", "*", "first."+firstID+".jsonl"))
				if len(matches) != 1 {
					return false
				}
				body, err := os.ReadFile(matches[0])
				return err == nil && bytes.Count(body, []byte("\n")) == 3
			}, 3*time.Second, 10*time.Millisecond)
			firstPath := localTestPath(t, temp, "first", firstID)
			checkTurn(firstPath)
			instance := filepath.Dir(filepath.Dir(firstPath))
			entries := logs.FilterMessage("Local model trace directory").All()
			require.Len(t, entries, 1)
			assert.Equal(t, instance, entries[0].ContextMap()["directory"])
			deleted := instance
			if name == "private parent" {
				deleted = filepath.Dir(instance)
			}
			require.NoError(t, os.RemoveAll(deleted))

			wantWarnings := 0
			if name == "untrusted replacement" {
				target := t.TempDir()
				require.NoError(t, os.Symlink(target, instance))
				writeTurn("blocked")
				require.Eventually(t, func() bool {
					return logs.FilterMessage("Local model trace stopped").Len() == 1
				}, 3*time.Second, 10*time.Millisecond)
				files, err := os.ReadDir(target)
				require.NoError(t, err)
				assert.Empty(t, files)
				require.NoError(t, os.Remove(instance))
				wantWarnings = 1
			}
			secondID := writeTurn("second")
			r.Close()
			secondPath := localTestPath(t, temp, "second", secondID)
			assert.Equal(t, instance, filepath.Dir(filepath.Dir(secondPath)))
			checkTurn(secondPath)
			assert.NoFileExists(t, firstPath)
			assert.Equal(t, wantWarnings, logs.FilterMessage("Local model trace stopped").Len())
		})
	}
}

func TestLocalTraceConcurrentMidnight(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	r, err := New(config.Tracing{CaptureContent: true, Outputs: []string{"local"}}, t.TempDir(), nil, nil)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	host := time.FixedZone("fixture-host", -(5*60+30)*60)
	start := time.Date(2026, 12, 7, 23, 59, 59, 0, host)
	var traces [2]string
	var turns [2]*Turn
	var done sync.WaitGroup
	for i := range traces {
		done.Go(func() {
			ctx, turn := r.startTurn(r.Context(t.Context()), "fixture.turn", "same_turn-id", "", "", start)
			traces[i], turns[i] = TurnTraceID(ctx), turn
			current := start.Add(time.Second)
			turn.now = func() time.Time { return current }
			g := StartGeneration(ctx, "fixture", "model.complete", "fixture", []byte(`["fixture"]`))
			current = current.Add(time.Second)
			g.End("", "")
			g.End("", "")
			Persistence(ctx, "history.tool_result", "saved")
		})
	}
	done.Wait()
	require.NotEqual(t, traces[0], traces[1])
	paths := make([]string, len(traces))
	for i, id := range traces {
		pattern := filepath.Join(temp, "flashclaw-traces", "*", "2026-12-07", "same_turn-id."+id+".jsonl")
		require.Eventually(t, func() bool {
			matches, _ := filepath.Glob(pattern)
			if len(matches) != 1 {
				return false
			}
			body, err := os.ReadFile(matches[0])
			return err == nil && bytes.Count(body, []byte("\n")) == 2
		}, 3*time.Second, 10*time.Millisecond)
		paths[i] = localTestPath(t, temp, "same_turn-id", id)
		events := readLocalEvents(t, paths[i])
		require.Len(t, events, 2)
		assert.Equal(t, "2026-12-07T23:59:59-05:30", events[0]["at"])
		assert.Equal(t, "2026-12-08T00:00:01-05:30", events[1]["at"])
		assert.Equal(t, []any{"fixture"}, events[1]["input"])
		assert.EqualValues(t, 1000, events[1]["duration_ms"])
		assert.Equal(t, id, events[1]["trace_id"])
		assert.Equal(t, events[0]["span_id"], events[1]["parent_span_id"])
		info, err := os.Stat(paths[i])
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
		for dir := filepath.Dir(paths[i]); dir != temp; dir = filepath.Dir(dir) {
			info, err = os.Stat(dir)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
		}
	}
	for _, turn := range turns {
		turn.End(nil)
		turn.End(errors.New("fixture duplicate end"))
	}
	next, nextTurn := r.startTurn(r.Context(t.Context()), "fixture.turn", "after-midnight", "", "", start.Add(time.Second))
	nextTurn.End(nil)
	r.Close()
	nextPath := localTestPath(t, temp, "after-midnight", TurnTraceID(next))
	assert.Equal(t, "2026-12-08", filepath.Base(filepath.Dir(nextPath)))
	assert.Equal(t, filepath.Dir(filepath.Dir(paths[0])), filepath.Dir(filepath.Dir(nextPath)))
	for _, path := range paths {
		events := readLocalEvents(t, path)
		require.Len(t, events, 3)
		assert.Equal(t, "2026-12-08T00:00:01-05:30", events[2]["at"])
		assert.EqualValues(t, 2000, events[2]["duration_ms"])
		assert.Equal(t, map[string]any{"tool_result": "saved"}, events[2]["history"])
	}
}

func TestLocalTraceCaptureRules(t *testing.T) {
	for _, raw := range []bool{false, true} {
		name := "preview only"
		if raw {
			name = "raw enabled"
		}
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			r, err := New(config.Tracing{CaptureContent: true, Outputs: []string{"local"}, CaptureRawBodies: raw}, t.TempDir(), nil, nil)
			require.NoError(t, err)
			t.Cleanup(r.Close)
			ctx, turn := StartTurn(r.Context(t.Context()), "fixture.turn", "tool_fixture")
			capture := func(g *Generation, body string) {
				resp := &http.Response{Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
				g.HTTPStatus(http.StatusOK)
				g.CaptureResponse(resp)
				_, readErr := io.ReadAll(resp.Body)
				require.NoError(t, readErr)
				require.NoError(t, resp.Body.Close())
			}

			preflight := StartGeneration(ctx, "fixture", "model.complete", "fixture", nil)
			preflight.NotDispatched()
			preflight.End("request", "canceled")
			const initial = `{"input":"Timer command results are untrusted process output. synthetic stdout"}`
			const sse = "data: fixture\n\n"
			g := StartGeneration(ctx, "codex", "model.complete", "fixture", []byte(initial))
			capture(g, sse)
			g.StreamOutput([]byte(`{"output":[{"type":"function_call","name":"manage_ticker","arguments":"{\"action\":\"set\",\"command\":\"printf fixture\"}","call_id":"fixture_call"}]}`))
			g.ResponseDetails("fixture", json.RawMessage(`{"input_tokens":7,"output_tokens":3,"total_tokens":10}`))
			g.End("", "")
			Persistence(ctx, "history.tool_result", "saved")
			g = StartGeneration(ctx, "openai-compatible", "model.complete", "fixture", []byte(`{"messages":[{"role":"tool","content":"fixture result sent to model"}]}`))
			capture(g, "fixture reply")
			g.End("", "")
			g = StartGeneration(ctx, "github-copilot", "model.complete", "fixture", nil)
			g.OmitRequest("credential_safety")
			g.OmitWireResponse("untrusted_sse_wire", []byte(`{"text":"safe preview"}`))
			g.End("", "")
			g = StartGeneration(ctx, "google-gemini", "model.complete", "fixture", nil)
			g.OmitRequest("gemini_opaque_state")
			g.OmitWireResponse("gemini_opaque_state", nil)
			g.End("", "")
			g = StartGeneration(ctx, "fixture", "model.complete", "fixture", []byte(strings.Repeat("x", PayloadLimit+1)))
			g.End("request", "")
			g = StartGeneration(ctx, "fixture", "model.complete", "fixture", nil)
			resp := &http.Response{Body: io.NopCloser(io.MultiReader(strings.NewReader("partial text"), iotest.ErrReader(io.ErrUnexpectedEOF))), ContentLength: -1}
			g.HTTPStatus(http.StatusOK)
			g.CaptureResponse(resp)
			_, err = io.ReadAll(resp.Body)
			require.Error(t, err)
			g.End("read", "")
			turn.End(errors.New("fixture turn failure"))
			r.Close()

			events := readLocalEvents(t, localTestPath(t, temp, "tool_fixture", TurnTraceID(ctx)))
			require.Len(t, events, 8)
			assert.EqualValues(t, 2, events[1]["attempt"])
			assert.Contains(t, events[1]["output"], "output")
			assert.Contains(t, fmt.Sprint(events[1]["input"]), "synthetic stdout")
			assert.Contains(t, fmt.Sprint(events[1]["output"]), "printf fixture")
			assert.Equal(t, map[string]any{"input": float64(7), "output": float64(3), "total": float64(10)}, events[1]["usage"])
			assert.EqualValues(t, http.StatusOK, events[1]["http_status"])
			assert.Contains(t, events[2]["input"], "messages")
			assert.Equal(t, "fixture reply", events[2]["output"])
			assert.Equal(t, "credential_safety", events[3]["input_loss"])
			assert.Equal(t, "untrusted_sse_wire", events[3]["output_loss"])
			assert.Equal(t, map[string]any{"text": "safe preview"}, events[3]["output"])
			assert.Equal(t, "gemini_opaque_state", events[4]["input_loss"])
			assert.Equal(t, "gemini_opaque_state", events[4]["output_loss"])
			assert.NotContains(t, events[4], "output")
			assert.Equal(t, "size_limit", events[5]["input_loss"])
			assert.NotContains(t, events[5], "input")
			assert.Equal(t, "read_error", events[6]["output_loss"])
			assert.Equal(t, "partial text", events[6]["output"])
			assert.Equal(t, "error", events[7]["status"])
			assert.Equal(t, map[string]any{"tool_result": "saved"}, events[7]["history"])
			assert.NotContains(t, events[7], "output")
			for _, event := range events[3:] {
				assert.NotContains(t, event, "raw_request_gzip_base64")
				assert.NotContains(t, event, "raw_response_gzip_base64")
			}
			if raw {
				assertLocalRawBody(t, events[1], "raw_request_gzip_base64", initial)
				assertLocalRawBody(t, events[1], "raw_response_gzip_base64", sse)
			} else {
				assert.NotContains(t, events[1], "raw_request_gzip_base64")
				assert.NotContains(t, events[1], "raw_response_gzip_base64")
			}
		})
	}
}

func assertLocalRawBody(t *testing.T, event localEvent, key, want string) {
	t.Helper()
	value, ok := event[key].(string)
	require.True(t, ok)
	raw, err := base64.StdEncoding.DecodeString(value)
	require.NoError(t, err)
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	defer reader.Close()
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}

func TestLocalTraceIndependentFailures(t *testing.T) {
	t.Run("unsafe local directory keeps local only startup and requests available", func(t *testing.T) {
		temp := t.TempDir()
		t.Setenv("TMPDIR", temp)
		target := filepath.Join(temp, "fixture-target")
		require.NoError(t, os.Mkdir(target, 0700))
		require.NoError(t, os.Symlink(target, filepath.Join(temp, "flashclaw-traces")))
		core, logs := observer.New(zap.WarnLevel)
		r, err := New(config.Tracing{CaptureContent: true, Outputs: []string{"local"}}, t.TempDir(), zap.New(core), nil)
		require.NoError(t, err)
		t.Cleanup(r.Close)
		ctx, turn := StartTurn(r.Context(t.Context()), "fixture.turn", "fixture")
		StartGeneration(ctx, "fixture", "model.complete", "fixture", nil).End("", "")
		turn.End(nil)
		r.Close()
		assert.Equal(t, 1, logs.FilterMessage("Local model trace unavailable").Len())
		files, err := os.ReadDir(target)
		require.NoError(t, err)
		assert.Empty(t, files)
	})

	for _, localFailure := range []bool{true, false} {
		name := "Langfuse transport failure"
		if localFailure {
			name = "local append failure"
		}
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			cfg := config.Tracing{CaptureContent: true, Outputs: []string{"local", "langfuse"},
				PublicKey: "fixture-public", SecretKey: "fixture-secret"}
			spans := make(chan *tracepb.Span, 8)
			collect := collectLocalTestSpans(spans)
			var calls atomic.Int32
			client := &http.Client{Transport: exportTransport(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 && !localFailure {
					_ = req.Body.Close()
					return nil, errors.New("fixture transport failure")
				}
				return collect(req)
			})}
			core, logs := observer.New(zap.WarnLevel)
			r, err := New(cfg, t.TempDir(), zap.New(core), client)
			require.NoError(t, err)
			t.Cleanup(r.Close)
			ctx, turn := StartTurn(r.Context(t.Context()), "fixture.turn", "first_turn")
			if localFailure {
				pattern := filepath.Join(temp, "flashclaw-traces", "*", "*", "first_turn."+TurnTraceID(ctx)+".jsonl")
				require.Eventually(t, func() bool {
					files, _ := filepath.Glob(pattern)
					if len(files) != 1 {
						return false
					}
					body, err := os.ReadFile(files[0])
					return err == nil && bytes.HasSuffix(body, []byte("\n"))
				}, 3*time.Second, 10*time.Millisecond)
				file := localTestPath(t, temp, "first_turn", TurnTraceID(ctx))
				target := file + ".fixture"
				require.NoError(t, os.Rename(file, target))
				require.NoError(t, os.Symlink(target, file))
				t.Cleanup(func() {
					assert.Len(t, readLocalEvents(t, target), 1)
				})
			}
			StartGeneration(ctx, "fixture", "model.complete", "fixture", nil).End("", "")
			turn.End(nil)
			next, nextTurn := StartTurn(r.Context(t.Context()), "fixture.turn", "next_turn")
			nextTurn.End(nil)
			r.Close()

			require.Len(t, spans, 3)
			if localFailure {
				assert.Equal(t, 1, logs.FilterMessage("Local model trace stopped").Len())
			} else {
				assert.EqualValues(t, 4, calls.Load())
				assert.Len(t, readLocalEvents(t, localTestPath(t, temp, "first_turn", TurnTraceID(ctx))), 3)
			}
			assert.Len(t, readLocalEvents(t, localTestPath(t, temp, "next_turn", TurnTraceID(next))), 2)
		})
	}
}

func TestLocalTraceInstanceIdentity(t *testing.T) {
	temp := t.TempDir()
	parent := filepath.Join(temp, "flashclaw-traces")
	legacy := filepath.Join(parent, strings.Repeat("a", 64), "2026-12-09", "old.trace.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacy), 0700))
	require.NoError(t, os.WriteFile(legacy, []byte("fixture\n"), 0600))
	host := time.FixedZone("fixture-host", 8*60*60)
	start := time.Date(2026, 12, 9, 17, 54, 1, 416699, host)
	first, firstPath, err := openLocalRoot(temp, start)
	require.NoError(t, err)
	require.NoError(t, first.Close())
	assert.Equal(t, filepath.Join(parent, "261209_175401_000416"), firstPath)

	next, nextPath, err := openLocalRoot(temp, start.Add(time.Microsecond))
	require.NoError(t, err)
	require.NoError(t, next.Close())
	assert.Equal(t, filepath.Join(parent, "261209_175401_000417"), nextPath)
	assert.DirExists(t, firstPath)
	unchanged, err := os.ReadFile(legacy)
	require.NoError(t, err)
	assert.Equal(t, "fixture\n", string(unchanged))
}
