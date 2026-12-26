package memory

import (
	"context"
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
	"flashclaw/internal/viking/vikingtest"
)

func TestLargeMemoryThroughAdaptersAndWriteback(t *testing.T) {
	existing := "input head" + strings.Repeat("雪", (2<<20)/3+1) + " input tail"
	addition := strings.Repeat("雪", (1<<20)/3+1) + "\nend"
	encoded, _ := json.Marshal([]memoryEntry{{Type: "事实", Title: "Addition", Body: addition, Refs: []string{}}})
	for _, backend := range []string{"openai", "gemini", "x-proxy"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			dir, store, _, scope := openTestWorkspace(t, "telegram")
			day := time.Now()
			through := finishTestTurn(t, store, scope, sqlite.Input{Body: "last daily turn"}, "silent", day)
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			entries := new(vikingtest.Entries)
			_, err = entries.Add(ctx, day, existing)
			require.NoError(t, err)
			var calls atomic.Int32
			w, err := Open(dir, entries, nil, memoryAdapter(t, backend, func(w http.ResponseWriter, r *http.Request) {
				var input dailyInput
				if assert.NoError(t, json.Unmarshal([]byte(readMemoryAdapterInput(t, r, backend)), &input)) {
					assert.True(t, input.ExistingDaily == existing)
					if assert.Len(t, input.Turns, 1) {
						assert.Equal(t, "last daily turn", input.Turns[0].User)
					}
				}
				if calls.Add(1) == 1 {
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					return
				}
				writeMemoryAdapterOutput(t, w, backend, string(encoded))
			}), zap.NewNop())
			require.NoError(t, err)
			defer w.Close()
			run := func() error { return w.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day) }
			require.Error(t, run())
			saved, err := store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Zero(t, saved.MemorizedThrough)
			require.NoError(t, run())
			saved, err = store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Equal(t, through, saved.MemorizedThrough)
			body, err := entries.Existing(ctx, day)
			require.NoError(t, err)
			require.True(t, body == existing+"\n\n# [事实] Addition\n\n"+addition)
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func memoryAdapter(t *testing.T, backend string, handler http.HandlerFunc) DailySummary {
	t.Helper()
	if backend == "x-proxy" {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		proxy, err := codex.NewLocalProxy(server.URL + "/v1")
		require.NoError(t, err)
		adapter, err := proxy.NewModel("fixture-model", "", "")
		require.NoError(t, err)
		return unscopedSummary(adapter.SummarizeDailyMemory)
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
		return unscopedSummary(adapter.SummarizeDailyMemory)
	}
	adapter, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture-model", "synthetic-key", "", client)
	require.NoError(t, err)
	return unscopedSummary(adapter.SummarizeDailyMemory)
}

func unscopedSummary(summarize func(context.Context, string, []string) (string, error)) DailySummary {
	return func(ctx context.Context, _ sqlite.Scope, input string, ids []string) (string, error) {
		return summarize(ctx, input, ids)
	}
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
