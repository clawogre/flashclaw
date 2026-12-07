package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"image"
	"image/png"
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

	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tracing"
	"flashclaw/internal/workspace"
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
	dir := t.TempDir()
	periods := filepath.Join(dir, "memory")
	require.NoError(t, os.Mkdir(periods, 0700))
	now := time.Now().UTC()
	const oldestDaysAgo = 21
	for daysAgo, body := range map[int]string{
		oldestDaysAgo: "weekly source " + secret,
		14:            "failed source",
		7:             "  ",
	} {
		name := now.AddDate(0, 0, -daysAgo).Format(time.DateOnly) + ".md"
		require.NoError(t, os.WriteFile(filepath.Join(periods, name), []byte(body), 0600))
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
			_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, "failed response "+secret)
			return w.Result(), nil
		case bytes.Contains(body, []byte("daily source "+secret)):
			if !bytes.Contains(body, []byte("data:image/png;base64,")) {
				t.Error("daily extraction did not resolve the scoped image")
			}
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
		Endpoint: "https://trace.invalid/api/public/otel/v1/traces",
	}, dir, zap.NewNop(), client)
	require.NoError(t, err)
	closeRecorder := sync.OnceFunc(recorder.Close)
	defer closeRecorder()

	ctx := t.Context()
	history, err := sqlite.Open(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer history.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	firstDay := now.AddDate(0, 0, -oldestDaysAgo)
	_, err = history.ActivateRollups(ctx, firstDay.Format(time.DateOnly), "UTC")
	require.NoError(t, err)
	channels := sqlite.NewChannels(history, sqlite.MediaRoots{Images: root, Attachments: root})
	channels.SetWorkspaceMemory(2)
	key := conversation.Key{ChatID: 1}
	identity := sqlite.Identity{Channel: "telegram", Connector: "bot:101", Principal: "42", ChatKind: "private", Chat: "1", Thread: "root"}
	authorize := func(_ context.Context, candidate sqlite.Identity) error {
		if candidate != identity {
			return sqlite.ErrNotFound
		}
		return nil
	}
	bound, err := channels.Bind(ctx, identity, nil, key, nil, authorize, false)
	require.NoError(t, err)
	defer bound.Media.Close()
	var pngData bytes.Buffer
	require.NoError(t, png.Encode(&pngData, image.NewNRGBA(image.Rect(0, 0, 3, 3))))
	imageID, err := bound.Images.Put(ctx, &pngData)
	require.NoError(t, err)
	provider, err := modelsFromConfig(config.Config{
		Providers: map[string]config.Provider{"summary": {Backend: "openai-compatible", BaseURL: "https://summary.invalid/v1", APIKey: secret}},
		Model:     config.Model{Ref: "summary/fixture-model"},
	}, "", nil, zap.NewNop())
	require.NoError(t, err)
	_, stop, err := startMemory(ctx,
		workspace.Layout{WorkDir: dir}, history, channels, provider.summaryModel, zap.NewNop(), recorder)
	require.NoError(t, err)
	stopWorker := sync.OnceFunc(stop)
	defer stopWorker()
	channels.RegisterConnection("telegram", identity.Connector, identity.Principal, authorize)
	synctest.Wait()
	require.Empty(t, requests, "worker must wait for both transports")
	id, err := bound.History.BeginImageTurn(ctx, key, "daily source "+secret, "", []string{imageID})
	require.NoError(t, err)
	require.NoError(t, bound.History.FinishTurn(ctx, key, id, "daily assistant fixture"))
	channels.RegisterConnection("feishu", "cli_fixture", "ou_actor", func(context.Context, sqlite.Identity) error {
		return sqlite.ErrNotFound
	})
	synctest.Wait()
	time.Sleep(time.Hour)
	synctest.Wait()
	stopWorker()
	closeRecorder()

	// The failed weekly rollup is retried on the hourly pass. The other
	// completed or empty sources do not produce additional requests.
	if got := strings.Join(requests, ","); got != "week,failed,month,day,failed" {
		t.Fatalf("model requests = %s", got)
	}
	for daysAgo, want := range map[int]string{oldestDaysAgo: "appended", 14: "", 7: "no_change"} {
		got, err := history.RollupResult(ctx, "day_to_week", now.AddDate(0, 0, -daysAgo).Format(time.DateOnly))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	require.NoDirExists(t, filepath.Join(dir, "data", "queue", "memory-epochs"))
	if !enabled {
		require.Empty(t, spans, "disabled tracing produced spans")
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
			if !strings.Contains(output, "failed response "+secret) {
				t.Error("missing original failed weekly output")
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

type fallbackMemorySummary struct{ summaryModel }

func (fallbackMemorySummary) SummarizeMemory(context.Context, string, string) (string, error) {
	panic("memory summarizer called after worker initialization failed")
}

func TestMemoryStartupFailureKeepsReadOnlyMarkdown(t *testing.T) {
	dir, data := t.TempDir(), t.TempDir()
	layout := workspace.Layout{WorkDir: dir, DataDir: data}
	cfg := config.Config{
		Storage: config.Storage{DBPath: filepath.Join(data, sqlite.Filename)},
		Memory:  config.Memory{Enabled: true},
	}
	ctx := t.Context()
	require.NoError(t, sqlite.CreateFresh(ctx, cfg.Storage.DBPath))
	store, err := sqlite.OpenExisting(ctx, cfg.Storage.DBPath)
	require.NoError(t, err)
	_, err = store.ActivateRollups(ctx, "2026-12-01", "UTC")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, os.Mkdir(filepath.Join(dir, "memory"), 0700))
	note := filepath.Join(dir, "memory", "MEMORY.md")
	require.NoError(t, os.WriteFile(note, []byte("fixture preference"), 0600))

	// A file where the worker needs a directory forces initialization to fail.
	badPeriods := filepath.Join(data, "memory")
	require.NoError(t, os.WriteFile(badPeriods, []byte("fixture obstruction"), 0600))
	served := false
	err = withStorage(ctx, zap.NewNop(), cfg, layout, nil, fallbackMemorySummary{}, 1,
		func(ctx context.Context, _ *sqlite.Channels, _ string, load func(context.Context) string) error {
			served = true
			require.NotNil(t, load)
			require.JSONEq(t, `[{"file":"MEMORY.md","text":"fixture preference"}]`, load(ctx))
			return nil
		})
	require.NoError(t, err)
	require.True(t, served)
	body, err := os.ReadFile(note)
	require.NoError(t, err)
	require.Equal(t, "fixture preference", string(body))
	body, err = os.ReadFile(badPeriods)
	require.NoError(t, err)
	require.Equal(t, "fixture obstruction", string(body))
}
