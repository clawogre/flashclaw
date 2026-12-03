package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
	"git.wolfogre.com/clawogre/flashclaw/internal/workspace"
)

func TestBackgroundMemoryTracing(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testBackgroundMemoryTracing(t, enabled)
			})
		})
	}
}

func testBackgroundMemoryTracing(t *testing.T, enabled bool) {
	const secret = "synthetic-memory-credential"
	dir, archive := t.TempDir(), t.TempDir()
	if err := os.Chmod(archive, 0700); err != nil {
		t.Fatal(err)
	}
	periods := filepath.Join(dir, "memory")
	if err := os.Mkdir(periods, 0700); err != nil {
		t.Fatal(err)
	}
	for daysAgo, body := range map[int]string{
		21: "weekly source " + secret,
		14: "failed source",
		7:  "  ",
	} {
		name := time.Now().AddDate(0, 0, -daysAgo).Format(time.DateOnly) + ".md"
		if err := os.WriteFile(filepath.Join(periods, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}

	var requests []string // Written only by the worker and read after it joins.
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		if r.Method != http.MethodPost || r.URL.Host != "summary.invalid" || r.URL.Path != "/v1/chat/completions" {
			return nil, fmt.Errorf("unexpected model request: %s %s", r.Method, r.URL)
		}
		w := httptest.NewRecorder()
		var kind string
		switch {
		case bytes.Contains(body, []byte("failed source")):
			requests = append(requests, "failed")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, `{"error":{"message":%q},"padding":%q}`, "failed response "+secret, strings.Repeat("a", tracing.PayloadLimit))
			return w.Result(), nil
		case bytes.Contains(body, []byte("daily source "+secret)):
			kind = "day"
		case bytes.Contains(body, []byte("weekly source "+secret)):
			kind = "week"
		case bytes.Contains(body, []byte("week result "+secret)):
			kind = "month"
		default:
			t.Error("unexpected summary input")
			return nil, fmt.Errorf("unrecognized summary input")
		}
		requests = append(requests, kind)
		_, _ = fmt.Fprintf(w, `{"model":"upstream-fixture","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, kind+" result "+secret)
		return w.Result(), nil
	})

	var mu sync.Mutex
	var spans []*tracepb.Span
	client := &http.Client{Transport: dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		body, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		if bytes.Contains(body, []byte(secret)) {
			t.Error("export contains fixture credential")
		}
		packet := new(collector.ExportTraceServiceRequest)
		if err := proto.Unmarshal(body, packet); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, resource := range packet.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				spans = append(spans, scope.Spans...)
			}
		}
		return httptest.NewRecorder().Result(), nil
	})}
	recorder, err := tracing.New(config.Tracing{
		CaptureContent: enabled, PublicKey: "fixture-public", SecretKey: "fixture-secret",
		Endpoint: "https://trace.invalid/api/public/otel/v1/traces", ArchiveDir: archive,
	}, dir, zap.NewNop(), client, secret)
	if err != nil {
		t.Fatal(err)
	}
	closeRecorder := sync.OnceFunc(recorder.Close)
	defer closeRecorder()

	ctx := t.Context()
	path := filepath.Join(dir, "db", "history.sqlite3")
	history, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	provider, err := modelsFromConfig(config.Config{Model: config.Model{
		Name: "fixture-model", BaseURL: "https://summary.invalid/v1", APIKey: secret,
	}}, "", nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	// Start with a chat omission flag on the caller to detect accidental inheritance.
	_, stop, err := startMemory(tracing.OmitWorkspaceMemoryInput(ctx),
		workspace.Layout{WorkDir: dir}, path, history, provider.summaryModel, zap.NewNop(), recorder)
	if err != nil {
		t.Fatal(err)
	}
	stopWorker := sync.OnceFunc(stop)
	defer stopWorker()
	key := conversation.Key{ChatID: 1}
	id, err := history.BeginTurn(ctx, key, "daily source "+secret)
	if err != nil {
		t.Fatal(err)
	}
	if err := history.FinishTurn(ctx, key, id, "daily assistant fixture"); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	time.Sleep(time.Hour)
	synctest.Wait()
	stopWorker()
	closeRecorder()

	// The failed weekly rollup is retried on the hourly pass. The other
	// completed or empty sources do not produce additional requests.
	if got := strings.Join(requests, ","); got != "week,failed,month,failed,day" {
		t.Fatalf("model requests = %s", got)
	}
	if !enabled {
		files, err := os.ReadDir(archive)
		if err != nil || len(files) != 0 || len(spans) != 0 {
			t.Fatalf("disabled tracing produced spans or archive entries: %d, %v, %v", len(spans), files, err)
		}
		return
	}

	counts := map[string]int{}
	for _, span := range spans {
		attrs := map[string]string{}
		for _, a := range span.Attributes {
			attrs[a.Key] = a.Value.GetStringValue()
		}
		const observation = "langfuse.observation."
		const metadata = observation + "metadata."
		if attrs[observation+"type"] != "generation" {
			continue
		}
		kind := strings.TrimPrefix(span.Name, "model.memory.")
		input, output := attrs[observation+"input"], attrs[observation+"output"]
		if span.StartTimeUnixNano == 0 || span.EndTimeUnixNano < span.StartTimeUnixNano {
			t.Errorf("invalid generation timestamps for %s", span.Name)
		}
		status := attrs[metadata+"http_status"]
		if status == "503" {
			counts["failed"]++
			ref := attrs[metadata+"output_archive_ref"]
			body, err := os.ReadFile(filepath.Join(archive, ref))
			if ref == "" || err != nil || output != "" || len(body) <= tracing.PayloadLimit ||
				!bytes.Contains(body, []byte("failed response")) || bytes.Contains(body, []byte(secret)) {
				t.Errorf("missing or unsanitized failed weekly archive: %q, %v", ref, err)
			}
			if span.Name != "model.memory.week" || span.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR ||
				attrs[metadata+"failure_phase"] != "http_status" || !strings.Contains(input, "failed source") {
				t.Error("missing failed weekly request details")
			}
			continue
		}
		counts[kind]++
		if span.Name != "model.memory."+kind || status != "200" ||
			attrs[observation+"model.name"] != "upstream-fixture" || attrs[metadata+"failure_phase"] != "" ||
			attrs[observation+"usage_details"] != `{"input":10,"output":5,"total":15}` ||
			attrs["langfuse.trace.name"] != "openai.summarize" || len(span.ParentSpanId) == 0 {
			t.Errorf("unexpected generation attributes for %s: %v", kind, attrs)
		}
		wantInput := map[string]string{"day": "daily source", "week": "weekly source", "month": "week result"}[kind]
		if wantInput == "" || !strings.Contains(input, wantInput) || !strings.Contains(output, kind+" result") {
			t.Errorf("missing synthetic %s input or output", kind)
		}
	}
	if len(counts) != 4 || counts["day"] != 1 || counts["week"] != 1 || counts["month"] != 1 || counts["failed"] != 2 {
		t.Fatalf("generation counts = %v", counts)
	}
}
