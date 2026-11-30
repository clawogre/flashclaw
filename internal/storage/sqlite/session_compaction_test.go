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
		fragmented    bool
	}{
		{name: "second batch fails", cause: providerErr},
		{name: "canceled in second batch", cause: context.Canceled, cancel: true},
		{name: "second fragment fails after a complete batch", cause: providerErr, fragmented: true},
		{name: "canceled in second fragment", cause: context.Canceled, cancel: true, fragmented: true},
		{name: "empty final summary", summary: " \t "},
		{name: "oversized final summary", summary: strings.Repeat("雪", 8_001)},
		{name: "final summary leaves no room after escaping", summary: strings.Repeat("\x00", 16_100)},
		{name: "reset races with save", summary: "stale summary", reset: true},
		{name: "summary would grow context", summary: strings.Repeat("long summary ", 50), noSavings: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
			store := openTestStore(t, path)
			writer := openTestStore(t, path)
			key := conversation.Key{ChatID: -20, ThreadID: 5}
			turns := []conversation.Turn{{User: "archived", Assistant: "archived answer"}}
			wantCalls := 2
			switch {
			case tc.noSavings:
				wantCalls = 1
				turns = append(turns, conversation.Turn{User: "short", Assistant: "answer"})
			case tc.fragmented:
				wantCalls = 3
				turns = append(turns, conversation.Turn{User: "ordinary", Assistant: "ordinary answer"},
					conversation.Turn{User: strings.Repeat("雪😀\x00", 18_000), Assistant: "complete this later"},
					conversation.Turn{User: "later question", Assistant: "later answer"})
			default:
				turns = append(turns, conversation.Turn{User: strings.Repeat("雪", 15_000), Assistant: "first raw reply"},
					conversation.Turn{User: strings.Repeat("海", 15_000), Assistant: "second raw reply"})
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
				if tc.fragmented && calls >= 2 {
					var body struct {
						Continuation *struct {
							Part  int
							Final bool
						}
					}
					if err := json.Unmarshal([]byte(transcript), &body); err != nil || body.Continuation == nil ||
						body.Continuation.Part != calls-1 || body.Continuation.Final {
						t.Fatalf("call %d did not contain the expected unfinished fragment: %v", calls, err)
					}
				}
				if calls < wantCalls {
					return "intermediate summary", nil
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
					return "", tc.cause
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
			if calls != wantCalls || !slices.Equal(phases, []conversation.CompactionPhase{conversation.CompactionStarted}) {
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
