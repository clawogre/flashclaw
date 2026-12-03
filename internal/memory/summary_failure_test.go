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

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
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
				rows: []conversation.StoredTurn{{ID: 1, Turn: conversation.Turn{User: summaryPrivateDetail}}},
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
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			if err := w.queue.Put(binary.LittleEndian.AppendUint64(nil, uint64(epochID))); err != nil {
				t.Fatal(err)
			}
			w.drain(t.Context())
			if calls != 1 {
				t.Fatalf("summarizer calls = %d, want 1", calls)
			}
			if files, err := listDir(w.files); err != nil || len(files) != 0 {
				t.Fatalf("failed summary wrote memory files: %v, %v", files, err)
			}
			checkSummaryFailureLog(t, logs.All(), "Memory extraction failed", map[string]any{
				"epoch_id": epochID, "stage": "summary_request", "reason": tc.reason,
			})
		})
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
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// The failed daily source and existing closed weekly source belong to
	// different weeks so the failed daily rollup does not block the monthly one.
	for _, source := range []string{"2026-12-07.md", "2026-11-w49.md"} {
		if err := w.files.WriteFile(source, []byte(summaryPrivateDetail), 0600); err != nil {
			t.Fatal(err)
		}
	}
	w.rollups(t.Context(), time.Date(2026, 12, 14, 0, 0, 0, 0, w.loc))
	checkSummaryFailureLog(t, logs.FilterMessage("Memory weekly rollup failed").All(), "Memory weekly rollup failed", map[string]any{
		"period": "2026-12-07.md", "stage": "summary_request", "reason": "request_timeout",
	})
	checkSummaryFailureLog(t, logs.FilterMessage("Memory monthly rollup failed").All(), "Memory monthly rollup failed", map[string]any{
		"period": "2026-11-w49.md", "stage": "summary_request", "reason": "input_too_large",
	})
	for _, target := range []struct{ name, checkpoint string }{
		{"2026-12-w50.md", "week-2026-12-07.md.done"},
		{"2026-11.md", "month-2026-11-w49.md.done"},
	} {
		if _, err := w.files.Lstat(target.name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("failed summary wrote %s: %v", target.name, err)
		}
		if _, err := w.state.Lstat(target.checkpoint); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("failed summary checkpoint %s: %v", target.checkpoint, err)
		}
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
					{ID: 1, Turn: conversation.Turn{User: large}},
					{ID: 2, Turn: conversation.Turn{User: "last selected turn"}},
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
			if err != nil {
				t.Fatal(err)
			}
			w, err := Open(t.TempDir(), "", src, func(_ context.Context, _, version int64) error {
				src.e.MemoryVersion = version
				return nil
			}, p.SummarizeMemory, zap.NewNop(), WithTextCounter(func(string) (int64, bool) {
				t.Fatal("daily extraction counted input tokens")
				return 0, false
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			if err := w.files.WriteFile(noteName, []byte(note), 0600); err != nil {
				t.Fatal(err)
			}
			err = w.extract(t.Context(), src.e.ID, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			var failure *summaryRequestError
			if !errors.As(err, &failure) || failure.reason != "input_too_large" || calls != 1 || src.e.MemoryVersion != 1 {
				t.Fatalf("daily result = %v, calls = %d, watermark = %d", err, calls, src.e.MemoryVersion)
			}
			if got, err := w.files.ReadFile(noteName); err != nil || string(got) != note {
				t.Fatalf("daily note changed: %v", err)
			}
			if _, err := w.state.Stat(pendingDailyName(src.e.ID)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("failed request wrote pending progress: %v", err)
			}
		})
	}
}
