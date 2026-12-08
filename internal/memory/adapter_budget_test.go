package memory

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite"
)

func TestLargeMemoryThroughAdaptersAndWriteback(t *testing.T) {
	const dayName = "2026-12-03.md"
	const weekName = "2026-11-w49.md"
	const monthName = "2026-11.md"
	largeInput := "input head " + strings.Repeat("雪", (2<<20)/3+1) + " input tail"
	addition := "# Addition\n" + strings.Repeat("雪", (1<<20)/3+1) + "\nend of addition"
	for _, backend := range []string{"openai", "gemini", "x-proxy"} {
		for _, kind := range []string{"day", "week", "month"} {
			t.Run(backend+"/"+kind, func(t *testing.T) {
				ctx := t.Context()
				dir, store, _, scope := openTestWorkspace(t, "telegram")
				day := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
				var source, target, notes, existing string
				var latest int64
				var epoch sqlite.Epoch
				switch kind {
				case "day":
					target, existing = dayName, largeInput
					latest = finishTestTurn(t, store, scope, sqlite.Input{Body: "last daily turn"}, "silent", day)
					var err error
					epoch, err = store.ActiveEpoch(ctx, scope)
					require.NoError(t, err)
				case "week":
					source, target, notes, existing = dayName, weekName, largeInput+" daily source", largeInput+" existing weekly note"
				case "month":
					source, target, notes, existing = weekName, monthName, largeInput+" weekly source", largeInput+" existing monthly note"
				}

				var calls atomic.Int32
				handle := func(w http.ResponseWriter, r *http.Request) {
					call := calls.Add(1)
					transcript := readMemoryAdapterInput(t, r, backend)
					if kind == "day" {
						var got dailyInput
						if assert.NoError(t, json.Unmarshal([]byte(transcript), &got)) {
							assert.True(t, got.ExistingDaily == existing, "existing daily text changed")
							if assert.Len(t, got.Turns, 1) {
								assert.Equal(t, "last daily turn", got.Turns[0].User)
							}
						}
					} else {
						var got rollupInput
						if assert.NoError(t, json.Unmarshal([]byte(transcript), &got)) {
							assert.Equal(t, source, got.Source)
							assert.Equal(t, target, got.Target)
							assert.True(t, got.NewNotes == notes, "source text changed")
							assert.True(t, got.Existing == existing, "existing target text changed")
						}
					}
					if call == 1 {
						w.WriteHeader(http.StatusRequestEntityTooLarge)
						return
					}
					writeMemoryAdapterOutput(t, w, backend, addition)
				}
				summarize := memoryAdapter(t, backend, handle)
				worker, err := Open(dir, "", summarize, zap.NewNop())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, worker.Close()) })
				require.NoError(t, worker.files.WriteFile(target, []byte(existing), 0600))
				if source != "" {
					require.NoError(t, worker.files.WriteFile(source, []byte(notes), 0600))
					require.NoError(t, worker.activateWorkspaceRollups(ctx, store, "UTC", time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC), noPendingDaily))
				}
				run := func() error {
					if kind == "day" {
						return worker.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day, nil)
					}
					return worker.workspaceRollup(ctx, kind, source, target)
				}
				require.Error(t, run())
				require.EqualValues(t, 1, calls.Load())
				unchanged, err := worker.files.ReadFile(target)
				require.NoError(t, err)
				require.True(t, string(unchanged) == existing, "provider rejection changed target")
				if kind == "day" {
					rejected, err := store.Epoch(ctx, scope, epoch.ID)
					require.NoError(t, err)
					require.Equal(t, epoch.MemorizedThrough, rejected.MemorizedThrough)
					require.Nil(t, rejected.PendingDay)
				} else {
					require.Empty(t, rollupResult(t, store, kind, source))
				}

				require.NoError(t, run())
				require.EqualValues(t, 2, calls.Load())
				marker := kind + " " + source
				if kind == "day" {
					saved, err := store.Epoch(ctx, scope, epoch.ID)
					require.NoError(t, err)
					require.Equal(t, latest, saved.MemorizedThrough)
					require.Nil(t, saved.PendingDay)
					marker = workspaceDailyMarker(epoch.ID, latest)
				} else {
					require.Equal(t, "appended", rollupResult(t, store, kind, source))
				}
				written, err := worker.files.ReadFile(target)
				require.NoError(t, err)
				want := existing + "\n\n" + addition + "\n" + markerLine(marker) + "\n"
				require.True(t, string(written) == want, "writeback changed input or addition")
			})
		}
	}
}

func memoryAdapter(t *testing.T, backend string, handler http.HandlerFunc) Summarizer {
	t.Helper()
	if backend == "x-proxy" {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		proxy, err := codex.NewLocalProxy(server.URL + "/v1")
		require.NoError(t, err)
		adapter, err := proxy.NewModel("fixture-model", "", "")
		require.NoError(t, err)
		return adapter.SummarizeMemory
	}
	client := &http.Client{Transport: dailyTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		recorder := httptest.NewRecorder()
		handler(recorder, r)
		return recorder.Result(), nil
	})}
	if backend == "gemini" {
		gemini, err := model.NewGemini("synthetic-key", client)
		require.NoError(t, err)
		adapter, err := gemini.NewModel("gemini-2.5-flash", "")
		require.NoError(t, err)
		return adapter.SummarizeMemory
	}
	adapter, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture-model", "synthetic-key", "", client)
	require.NoError(t, err)
	return adapter.SummarizeMemory
}

func readMemoryAdapterInput(t *testing.T, r *http.Request, backend string) string {
	t.Helper()
	type part struct{ Text string }
	var wire struct {
		Messages []struct{ Content string }
		Contents []struct{ Parts []part }
		Input    []struct{ Content []part }
	}
	if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&wire)) {
		return ""
	}
	switch backend {
	case "gemini":
		if assert.Len(t, wire.Contents, 1) && assert.Len(t, wire.Contents[0].Parts, 1) {
			return wire.Contents[0].Parts[0].Text
		}
	case "x-proxy":
		if assert.Len(t, wire.Input, 1) && assert.Len(t, wire.Input[0].Content, 1) {
			return wire.Input[0].Content[0].Text
		}
	default:
		if assert.Len(t, wire.Messages, 2) {
			return wire.Messages[1].Content
		}
	}
	return ""
}

func writeMemoryAdapterOutput(t *testing.T, w http.ResponseWriter, backend, addition string) {
	t.Helper()
	body, err := json.Marshal(addition)
	if !assert.NoError(t, err) {
		return
	}
	var format string
	switch backend {
	case "gemini":
		w.Header().Set("Content-Type", "text/event-stream")
		format = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":%s}]},\"finishReason\":\"STOP\"}]}\n\n"
	case "x-proxy":
		w.Header().Set("Content-Type", "text/event-stream")
		format = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":%s}]}]}}\n\n"
	default:
		format = `{"choices":[{"message":{"role":"assistant","content":%s},"finish_reason":"stop"}]}`
	}
	_, err = fmt.Fprintf(w, format, body)
	assert.NoError(t, err)
}
