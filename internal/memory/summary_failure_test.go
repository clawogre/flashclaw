package memory

import (
	"context"
	"encoding/binary"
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
)

const summaryPrivateDetail = "synthetic private prompt and credential at https://backend.invalid/private"

func TestExtractionSummaryFailureDiagnostic(t *testing.T) {
	const epochID = int64(9)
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
			source := &fakeEpochSource{
				e:    conversation.Epoch{ID: epochID, CurrentVersion: 1},
				rows: []conversation.StoredTurn{{ID: 1, User: summaryPrivateDetail}},
			}
			core, logs := observer.New(zap.ErrorLevel)
			calls := 0
			w, err := Open(t.TempDir(), "", source, func(context.Context, int64, int64) error {
				t.Fatal("failed summary advanced the memory version")
				return nil
			}, func(_ context.Context, kind, _ string) (string, error) {
				calls++
				if kind != "day" {
					t.Fatalf("summarizer got %q, want day", kind)
				}
				return "", fmt.Errorf("%s: %w", summaryPrivateDetail, tc.cause)
			}, zap.New(core))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.queue.Put(binary.LittleEndian.AppendUint64(nil, uint64(epochID))))
			w.drain(t.Context())
			require.Equal(t, 1, calls, "summarizer calls = %d, want 1", calls)
			if files, err := listDir(w.files); err != nil || len(files) != 0 {
				t.Fatalf("failed summary wrote memory files: %v, %v", files, err)
			}
			checkSummaryFailureLog(t, logs.All(), "Memory extraction failed", map[string]any{
				"epoch_id": epochID, "stage": "summary_request", "reason": tc.reason,
			})
		})
	}
}

func TestDailySummaryValidation(t *testing.T) {
	const epochID = int64(9)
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
			src := &fakeEpochSource{
				e:    conversation.Epoch{ID: epochID, MemoryVersion: 1, CurrentVersion: 2},
				rows: []conversation.StoredTurn{{ID: 1}, {ID: 2, User: summaryPrivateDetail}},
			}
			core, logs := observer.New(zap.ErrorLevel)
			calls, advances := 0, 0
			w, err := Open(t.TempDir(), "", src, func(_ context.Context, id, version int64) error {
				advances++
				require.Equal(t, epochID, id)
				require.EqualValues(t, 2, version)
				src.e.MemoryVersion = version
				return nil
			}, func(_ context.Context, kind, input string) (string, error) {
				calls++
				require.Equal(t, "day", kind)
				require.Contains(t, input, summaryPrivateDetail)
				return tc.output, nil
			}, zap.New(core))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.queue.Put(binary.LittleEndian.AppendUint64(nil, uint64(epochID))))
			w.drain(t.Context())
			require.Zero(t, w.queue.Depth())
			w.drain(t.Context())
			require.Equal(t, 1, calls)

			files, err := listDir(w.files)
			require.NoError(t, err)
			if tc.reason != "" {
				require.Zero(t, advances)
				require.EqualValues(t, 1, src.e.MemoryVersion)
				require.Empty(t, files)
				checkSummaryFailureLog(t, logs.All(), "Memory extraction failed", map[string]any{
					"epoch_id": epochID, "stage": "invalid_summary", "reason": tc.reason,
				})
				return
			}
			require.Zero(t, logs.Len())
			require.Equal(t, 1, advances)
			require.EqualValues(t, 2, src.e.MemoryVersion)
			if tc.addition == "" {
				require.Empty(t, files)
				return
			}
			require.Len(t, files, 1)
			content, err := w.files.ReadFile(files[0].Name())
			require.NoError(t, err)
			require.Equal(t, "\n\n"+tc.addition+"\n"+markerLine(dailyMarker(epochID, 2))+"\n", string(content))
		})
	}
}

func TestInvalidRollupSummaryRetries(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	calls := map[string]int{}
	w, err := Open(t.TempDir(), "", nil, nil, func(_ context.Context, kind, input string) (string, error) {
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
		done, err := store.MemoryRollupDone(t.Context(), target.kind, target.source)
		require.NoError(t, err)
		require.False(t, done)
	}
	w.rollups(t.Context(), today)
	w.rollups(t.Context(), today)
	require.Equal(t, map[string]int{"week": 2, "month": 2}, calls)
	require.Len(t, logs.All(), len(targets))
	for _, target := range targets {
		done, err := store.MemoryRollupDone(t.Context(), target.kind, target.source)
		require.NoError(t, err)
		require.True(t, done)
		_, err = w.files.Lstat(target.target)
		require.ErrorIs(t, err, fs.ErrNotExist)
	}
}

func TestRollupSummaryFailureDiagnostic(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	w, err := Open(t.TempDir(), "", nil, nil, func(_ context.Context, kind, _ string) (string, error) {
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
		done, err := store.MemoryRollupDone(t.Context(), target.kind, target.source)
		require.NoError(t, err)
		require.False(t, done)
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
			src := &fakeEpochSource{e: conversation.Epoch{ID: 9, MemoryVersion: 1, CurrentVersion: 2},
				rows: []conversation.StoredTurn{
					{ID: 1, User: large},
					{ID: 2, User: "last selected turn"},
				}}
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
			w, err := Open(t.TempDir(), "", src, func(_ context.Context, _, version int64) error {
				src.e.MemoryVersion = version
				return nil
			}, p.SummarizeMemory, zap.NewNop(), WithTextCounter(func(string) (int64, bool) {
				t.Fatal("daily extraction counted input tokens")
				return 0, false
			}))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.files.WriteFile(noteName, []byte(note), 0600))
			err = w.extract(t.Context(), src.e.ID, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			var failure *summaryRequestError
			if !errors.As(err, &failure) || failure.reason != "input_too_large" || calls != 1 || src.e.MemoryVersion != 1 {
				t.Fatalf("daily result = %v, calls = %d, watermark = %d", err, calls, src.e.MemoryVersion)
			}
			if got, err := w.files.ReadFile(noteName); err != nil || string(got) != note {
				t.Fatalf("daily note changed: %v", err)
			}
		})
	}
}
