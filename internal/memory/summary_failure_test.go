package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	"flashclaw/internal/storage/sqlite/single"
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
			finishTestTurn(t, store, scope, single.Input{Body: summaryPrivateDetail}, "silent", day)
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			core, logs := observer.New(zap.ErrorLevel)
			calls := 0
			w, err := Open(dir, "", func(_ context.Context, kind, _ string) (string, error) {
				calls++
				if kind != "day" {
					t.Fatalf("summarizer got %q, want day", kind)
				}
				return "", fmt.Errorf("%s: %w", summaryPrivateDetail, tc.cause)
			}, zap.New(core))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.ActivateWorkspaceMemory(ctx, store, "UTC", day,
				func(ctx context.Context, after int64, limit int) ([]single.ScopedIdentity, int64, error) {
					return store.AuthorizedPage(ctx, identity.Channel, identity.Connector, identity.Principal, after, limit, allowTestScope)
				}, nil))
			w.drainWorkspace(ctx)
			latest, err := store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Zero(t, latest.MemorizedThrough)
			require.Equal(t, 1, calls, "summarizer calls = %d, want 1", calls)
			if files, err := listDir(w.files); err != nil || len(files) != 0 {
				t.Fatalf("failed summary wrote memory files: %v, %v", files, err)
			}
			checkSummaryFailureLog(t, logs.All(), "Workspace memory extraction failed", map[string]any{
				"epoch_id": epoch.ID, "stage": "summary_request", "reason": tc.reason,
			})
		})
	}
}

func TestDailySummaryValidation(t *testing.T) {
	atLimit := strings.Repeat("雪", (24<<10)/len("雪"))
	for _, tc := range []struct {
		name, output, reason, addition string
	}{
		{name: "empty after trim", output: " \r\n\t\u3000", reason: "empty_after_trim"},
		{name: "one byte over", output: atLimit + "x", reason: "output_too_large"},
		{name: "embedded marker", output: summaryPrivateDetail + " <!-- flashclaw-memory:fixture -->", reason: "reserved_block_marker"},
		{name: "oversize before marker", output: atLimit + "<!-- flashclaw-memory:fixture -->", reason: "output_too_large"},
		{name: "trimmed byte limit", output: " \n" + atLimit + "\u3000", addition: atLimit},
		{name: "trimmed no change", output: " \nNO_CHANGE\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir, store, identity, scope := openTestWorkspace(t, "telegram")
			day := time.Now()
			first := finishTestTurn(t, store, scope, single.Input{}, "silent", day)
			last := finishTestTurn(t, store, scope, single.Input{Body: summaryPrivateDetail}, "silent", day)
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			require.NoError(t, store.MemorizeNoChange(ctx, scope, epoch.ID, 0, first))
			core, logs := observer.New(zap.ErrorLevel)
			calls := 0
			w, err := Open(dir, "", func(_ context.Context, kind, input string) (string, error) {
				calls++
				require.Equal(t, "day", kind)
				require.Contains(t, input, summaryPrivateDetail)
				return tc.output, nil
			}, zap.New(core))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.ActivateWorkspaceMemory(ctx, store, "UTC", day,
				func(ctx context.Context, after int64, limit int) ([]single.ScopedIdentity, int64, error) {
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

			files, err := listDir(w.files)
			require.NoError(t, err)
			if tc.reason != "" {
				require.Equal(t, first, latest.MemorizedThrough)
				require.Empty(t, files)
				checkSummaryFailureLog(t, logs.All(), "Workspace memory extraction failed", map[string]any{
					"epoch_id": epoch.ID, "stage": "invalid_summary", "reason": tc.reason,
				})
				return
			}
			require.Zero(t, logs.Len())
			require.Equal(t, last, latest.MemorizedThrough)
			if tc.addition == "" {
				require.Empty(t, files)
				return
			}
			require.Len(t, files, 1)
			content, err := w.files.ReadFile(files[0].Name())
			require.NoError(t, err)
			require.Equal(t, "\n\n"+tc.addition+"\n"+markerLine(workspaceDailyMarker(epoch.ID, last))+"\n", string(content))
		})
	}
}

func TestInvalidRollupSummaryRetries(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	calls := map[string]int{}
	w, err := Open(t.TempDir(), "", func(_ context.Context, kind, input string) (string, error) {
		calls[kind]++
		require.Contains(t, input, summaryPrivateDetail)
		if calls[kind] == 1 {
			return summaryPrivateDetail + " <!-- flashclaw-memory:fixture -->", nil
		}
		return "NO_CHANGE", nil
	}, zap.New(core))
	require.NoError(t, err)
	defer w.Close()
	store := activateTestRollups(t, w, "2026-11-30")
	const daily, weekly = "2026-12-07.md", "2026-11-w49.md"
	for _, source := range []string{daily, weekly} {
		require.NoError(t, w.files.WriteFile(source, []byte(summaryPrivateDetail), 0600))
	}
	targets := []struct{ kind, source, target, message string }{
		{"week", daily, "2026-12-w50.md", "Memory weekly rollup failed"},
		{"month", weekly, "2026-11.md", "Memory monthly rollup failed"},
	}
	today := time.Date(2026, 12, 14, 0, 0, 0, 0, w.loc)
	w.rollups(t.Context(), today)
	require.Len(t, logs.All(), len(targets))
	for _, target := range targets {
		checkSummaryFailureLog(t, logs.FilterMessage(target.message).All(), target.message, map[string]any{
			"period": target.source, "stage": "invalid_summary", "reason": "reserved_block_marker",
		})
		_, err := w.files.Lstat(target.target)
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.Empty(t, rollupResult(t, store, target.kind, target.source))
	}
	w.rollups(t.Context(), today)
	w.rollups(t.Context(), today)
	require.Equal(t, map[string]int{"week": 2, "month": 2}, calls)
	require.Len(t, logs.All(), len(targets))
	for _, target := range targets {
		require.Equal(t, "no_change", rollupResult(t, store, target.kind, target.source))
		_, err := w.files.Lstat(target.target)
		require.ErrorIs(t, err, fs.ErrNotExist)
	}
}

func TestRollupSummaryFailureDiagnostic(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	w, err := Open(t.TempDir(), "", func(_ context.Context, kind, _ string) (string, error) {
		switch kind {
		case "week":
			return "", fmt.Errorf("%s: %w", summaryPrivateDetail, context.DeadlineExceeded)
		case "month":
			return "", fmt.Errorf("%s: %w", summaryPrivateDetail, conversation.ErrCompactionInputTooLarge)
		default:
			t.Fatalf("unexpected summary kind %q", kind)
			return "", nil
		}
	}, zap.New(core))
	require.NoError(t, err)
	defer w.Close()
	store := activateTestRollups(t, w, "2026-11-30")
	// The failed daily source and existing closed weekly source belong to
	// different weeks so the failed daily rollup does not block the monthly one.
	for _, source := range []string{"2026-12-07.md", "2026-11-w49.md"} {
		require.NoError(t, w.files.WriteFile(source, []byte(summaryPrivateDetail), 0600))
	}
	w.rollups(t.Context(), time.Date(2026, 12, 14, 0, 0, 0, 0, w.loc))
	checkSummaryFailureLog(t, logs.FilterMessage("Memory weekly rollup failed").All(), "Memory weekly rollup failed", map[string]any{
		"period": "2026-12-07.md", "stage": "summary_request", "reason": "request_timeout",
	})
	checkSummaryFailureLog(t, logs.FilterMessage("Memory monthly rollup failed").All(), "Memory monthly rollup failed", map[string]any{
		"period": "2026-11-w49.md", "stage": "summary_request", "reason": "input_too_large",
	})
	for _, target := range []struct{ name, kind, source string }{
		{"2026-12-w50.md", "week", "2026-12-07.md"},
		{"2026-11.md", "month", "2026-11-w49.md"},
	} {
		if _, err := w.files.Lstat(target.name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("failed summary wrote %s: %v", target.name, err)
		}
		require.Empty(t, rollupResult(t, store, target.kind, target.source))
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
	const noteName = "2026-12-01.md"
	note := strings.Repeat("x", requestBudget+1)
	large := strings.Repeat("雪", requestTokenBudget+1)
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
			first := finishTestTurn(t, store, scope, single.Input{Body: large}, "silent", day)
			finishTestTurn(t, store, scope, single.Input{Body: "last selected turn"}, "silent", day)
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
			w, err := Open(dir, "", p.SummarizeMemory, zap.NewNop(), WithTextCounter(func(string) (int64, bool) {
				t.Fatal("daily extraction counted input tokens")
				return 0, false
			}))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.files.WriteFile(noteName, []byte(note), 0600))
			extractErr := w.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day, nil)
			var failure *summaryRequestError
			require.ErrorAs(t, extractErr, &failure)
			require.Equal(t, "input_too_large", failure.reason)
			require.Equal(t, 1, calls)
			latest, err := store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Equal(t, first, latest.MemorizedThrough)
			if got, err := w.files.ReadFile(noteName); err != nil || string(got) != note {
				t.Fatalf("daily note changed: %v", err)
			}
		})
	}
}
