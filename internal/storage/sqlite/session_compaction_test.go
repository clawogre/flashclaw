package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

type compactionModel func(context.Context, string) (string, error)

func (m compactionModel) Summarize(ctx context.Context, transcript string) (string, error) {
	return m(ctx, transcript)
}

func (compactionModel) Complete(context.Context, []conversation.Message) (string, error) {
	return "", errors.New("unexpected normal completion")
}

func TestSessionCompactionFailurePreservesSQLiteContext(t *testing.T) {
	providerErr := errors.New("simulated provider error")
	for _, tc := range []struct {
		name, summary string
		cause         error
		cancel        bool
		reset         bool
		noSavings     bool
	}{
		{name: "provider error", cause: providerErr},
		{name: "request timeout", cause: context.DeadlineExceeded},
		{name: "context overflow", cause: conversation.ErrCompactionInputTooLarge},
		{name: "canceled during request", cause: context.Canceled, cancel: true},
		{name: "empty summary", summary: " \t "},
		{name: "invalid UTF-8 summary", summary: "partial text\xff"},
		{name: "truncated provider response", summary: "partial text", cause: providerErr},
		{name: "reset races with save", summary: "stale summary", reset: true},
		{name: "summary would grow context", summary: strings.Repeat("long summary ", 50), noSavings: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
			store := openTestStore(t, path)
			writer := openTestStore(t, path)
			key := conversation.Key{ChatID: -20, ThreadID: 5}
			turns := []conversation.Turn{{User: "archived", Assistant: "archived answer"}}
			if tc.noSavings {
				turns = append(turns, conversation.Turn{User: "short", Assistant: "answer"})
			} else {
				turns = append(turns, conversation.Turn{User: "earlier", Assistant: "earlier answer"},
					conversation.Turn{User: strings.Repeat("雪😀\x00", 80_000), Assistant: "last answer"})
			}
			for _, turn := range turns {
				appendTestTurn(t, store, key, turn)
			}
			initial := conversation.ContextState{LastID: int64(len(turns))}
			checkSave(t, store, key, initial, 1, "previous summary", true)
			initial.ThroughID, initial.Summary = 1, "previous summary"

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			var phases []conversation.CompactionPhase
			ctx = conversation.WithCompactionObserver(ctx, func(e conversation.CompactionProgress) { phases = append(phases, e.Phase) })
			model := compactionModel(func(_ context.Context, transcript string) (string, error) {
				checkContext(t, writer, key, initial)
				calls++
				var body struct {
					PreviousSummary string `json:"previous_summary"`
					Turns           []conversation.Turn
				}
				if err := json.Unmarshal([]byte(transcript), &body); err != nil || body.PreviousSummary != initial.Summary || !slices.Equal(body.Turns, turns[1:]) {
					t.Fatalf("manual request lost history or prior summary: %v", err)
				}
				switch {
				case tc.reset:
					if err := conversation.New(nil, writer, key).Reset(ctx); err != nil {
						t.Fatalf("reset during compaction: %v", err)
					}
				case tc.cancel:
					cancel()
					// A result arriving after cancellation must not be saved.
					return "late summary", nil
				case tc.cause != nil:
					return tc.summary, tc.cause
				}
				return tc.summary, nil
			})
			result, err := conversation.New(model, store, key).Compact(ctx)
			if tc.noSavings {
				if err != nil || result.Outcome != conversation.CompactionNoSavings || result.BeforeTokens != result.AfterTokens {
					t.Fatalf("manual result = %+v, err = %v", result, err)
				}
			} else if !errors.Is(err, conversation.ErrCompaction) || (tc.cause != nil && !errors.Is(err, tc.cause)) {
				t.Fatalf("manual result = %+v, err = %v", result, err)
			}
			if calls != 1 || !slices.Equal(phases, []conversation.CompactionPhase{conversation.CompactionStarted}) {
				t.Fatalf("summaries = %d, progress phases = %v", calls, phases)
			}
			if tc.reset {
				initial.ThroughID, initial.Summary = initial.LastID, ""
			}
			checkContext(t, writer, key, initial)
			rows, err := writer.OldestTurns(t.Context(), key, 0, initial.LastID, len(turns))
			if err != nil || len(rows) != len(turns) {
				t.Fatalf("archive has %d rows, err = %v", len(rows), err)
			}
			for i, row := range rows {
				if row.ID != int64(i+1) || row.Turn != turns[i] {
					t.Fatalf("archived turn %d changed", i)
				}
			}
		})
	}
}
