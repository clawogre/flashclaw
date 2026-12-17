package memory

import (
	"context"
	"encoding/json"
	"errors"
	"flashclaw/internal/viking/vikingtest"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite"
)

const summaryPrivateDetail = "synthetic private prompt and credential at https://backend.invalid/private"

func TestExtractionSummaryFailureDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		cause        error
	}{
		{"deadline", "request_timeout", context.DeadlineExceeded},
		{"canceled", "request_canceled", context.Canceled},
		{"login", "codex_login_required", codex.ErrLoginRequired},
		{"input limit", "input_too_large", conversation.ErrCompactionInputTooLarge},
		{"unrecognized text", "unknown", errors.New("context deadline exceeded: Codex login required")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, store, identity, scope := openTestWorkspace(t, "telegram")
			day := time.Now()
			finishTestTurn(t, store, scope, sqlite.Input{Body: summaryPrivateDetail}, "silent", day)
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			core, logs := observer.New(zap.ErrorLevel)
			calls := 0
			entries := new(vikingtest.Entries)
			w, err := Open(dir, entries, nil, func(_ context.Context, kind, _ string) (string, error) {
				calls++
				if kind != "day" {
					t.Fatalf("summarizer got %q, want day", kind)
				}
				return "", fmt.Errorf("%s: %w", summaryPrivateDetail, tc.cause)
			}, zap.New(core))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.ActivateWorkspaceMemory(ctx, store, "UTC", day,
				func(ctx context.Context, after int64, limit int) ([]sqlite.ScopedIdentity, int64, error) {
					return store.AuthorizedPage(ctx, identity.Channel, identity.Connector, identity.Principal, after, limit, allowTestScope)
				}, nil))
			w.drainWorkspace(ctx)
			latest, err := store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Zero(t, latest.MemorizedThrough)
			require.Equal(t, 1, calls, "summarizer calls = %d, want 1", calls)
			body, err := entries.Existing(ctx, day)
			require.NoError(t, err)
			require.Empty(t, body)
			checkSummaryFailureLog(t, logs.All(), "Workspace memory extraction failed", map[string]any{
				"epoch_id": epoch.ID, "stage": "summary_request", "reason": tc.reason,
			})
		})
	}
}

func TestDailySummaryValidation(t *testing.T) {
	large := strings.Repeat("雪", (24<<10)/len("雪")+1)
	for _, tc := range []struct {
		name, output, reason, addition string
	}{
		{name: "empty after trim", output: " \r\n\t\u3000", reason: "expected_json_array_of_memory_objects"},
		{name: "large addition", output: large + "x", addition: large + "x"},
		{name: "embedded marker", output: summaryPrivateDetail + " <!-- flashclaw-memory:fixture -->", reason: "expected_json_array_of_memory_objects"},
		{name: "reserved marker in large addition", output: large + "<!-- flashclaw-memory:fixture -->", reason: "expected_json_array_of_memory_objects"},
		{name: "trimmed large addition", output: " \n" + large + "\u3000", addition: large},
		{name: "invalid second title", output: `[{"type":"状态","title":"Valid","refs":[]},{"type":"事实","title":"multi\nline","refs":[]}]`, reason: "invalid_memory_entry"},
		{name: "empty batch", output: "  [ ]\n"},
		{name: "old sentinel is invalid", output: " \nNO_CHANGE\t", reason: "expected_json_array_of_memory_objects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, store, identity, scope := openTestWorkspace(t, "telegram")
			day := time.Now()
			first := finishTestTurn(t, store, scope, sqlite.Input{}, "silent", day)
			last := finishTestTurn(t, store, scope, sqlite.Input{Body: summaryPrivateDetail}, "silent", day)
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			require.NoError(t, store.MemorizeNoChange(ctx, scope, epoch.ID, 0, first))
			core, logs := observer.New(zap.ErrorLevel)
			calls := 0
			entries := new(vikingtest.Entries)
			w, err := Open(dir, entries, nil, func(_ context.Context, kind, input string) (string, error) {
				calls++
				require.Equal(t, "day", kind)
				require.Contains(t, input, summaryPrivateDetail)
				if tc.addition != "" {
					b, _ := json.Marshal([]memoryEntry{{Type: "事实", Title: "Addition", Body: tc.addition, Refs: []string{}}})
					return string(b), nil
				}
				return tc.output, nil
			}, zap.New(core))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.ActivateWorkspaceMemory(ctx, store, "UTC", day,
				func(ctx context.Context, after int64, limit int) ([]sqlite.ScopedIdentity, int64, error) {
					return store.AuthorizedPage(ctx, identity.Channel, identity.Connector, identity.Principal, after, limit, allowTestScope)
				}, nil))
			w.drainWorkspace(ctx)
			latest, err := store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			if tc.reason == "" {
				w.drainWorkspace(ctx)
				w.drainWorkspace(ctx)
			}
			require.Equal(t, 1, calls)

			content, err := entries.Existing(ctx, day)
			require.NoError(t, err)
			if tc.reason != "" {
				require.Equal(t, first, latest.MemorizedThrough)
				require.Empty(t, content)
				checkSummaryFailureLog(t, logs.All(), "Workspace memory extraction failed", map[string]any{
					"epoch_id": epoch.ID, "stage": "invalid_summary", "reason": tc.reason,
				})
				return
			}
			require.Zero(t, logs.Len())
			require.Equal(t, last, latest.MemorizedThrough)
			if tc.addition == "" {
				require.Empty(t, content)
				return
			}
			require.Equal(t, "# [事实] Addition\n\n"+tc.addition, content)
		})
	}
}

func checkSummaryFailureLog(t *testing.T, logs []observer.LoggedEntry, msg string, want map[string]any) {
	t.Helper()
	if len(logs) != 1 || logs[0].Message != msg {
		t.Fatalf("expected one %q log, got %v", msg, logs)
	}
	// Match every field to rule out leaking raw provider errors or memory text.
	if got := logs[0].ContextMap(); !reflect.DeepEqual(got, want) {
		t.Fatalf("fields = %v, want %v", got, want)
	}
}

type dailyTestTransport func(*http.Request) (*http.Response, error)

func (f dailyTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDailyUpstreamLimitPreservesNoteAndWatermark(t *testing.T) {
	note := strings.Repeat("x", (1<<20)+1)
	large := strings.Repeat("雪", 180_001)
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP 413", http.StatusRequestEntityTooLarge, "fixture limit"},
		{"context overflow", http.StatusBadRequest, `{"error":{"code":"context_length_exceeded"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, store, _, scope := openTestWorkspace(t, "telegram")
			day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
			first := finishTestTurn(t, store, scope, sqlite.Input{Body: large}, "silent", day)
			finishTestTurn(t, store, scope, sqlite.Input{Body: "last selected turn"}, "silent", day)
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			require.NoError(t, store.MemorizeNoChange(ctx, scope, epoch.ID, 0, first))
			calls := 0
			client := &http.Client{Transport: dailyTestTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls++
				var wire struct{ Messages []struct{ Content string } }
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil || len(wire.Messages) != 2 {
					t.Fatalf("invalid daily request: %v", err)
				}
				var got dailyInput
				if err := json.Unmarshal([]byte(wire.Messages[1].Content), &got); err != nil || got.ExistingDaily != note ||
					len(got.Turns) != 2 || got.Turns[0].User != large || got.Turns[1].User != "last selected turn" {
					t.Fatalf("daily input changed: %v", err)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			p, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic-token", "", client)
			require.NoError(t, err)
			entries := new(vikingtest.Entries)
			w, err := Open(dir, entries, nil, p.SummarizeMemory, zap.NewNop())
			require.NoError(t, err)
			defer w.Close()
			_, err = entries.Add(ctx, day, note)
			require.NoError(t, err)
			extractErr := w.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day, nil)
			var failure *summaryRequestError
			require.ErrorAs(t, extractErr, &failure)
			require.Equal(t, "input_too_large", failure.reason)
			require.Equal(t, 1, calls)
			latest, err := store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Equal(t, first, latest.MemorizedThrough)
			if got, err := entries.Existing(ctx, day); err != nil || string(got) != note {
				t.Fatalf("daily note changed: %v", err)
			}
		})
	}
}
