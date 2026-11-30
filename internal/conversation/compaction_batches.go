package conversation

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
)

const (
	compactionBatchUnits = (compactionBatchTokens - messageFramingTokens) * tokenUnitsPerToken
	emptyTurnUnits       = int64(len(`{"user":"","assistant":"","unfinished":false}`))
	toolHistoryField     = int64(len(`,"tool_history":""`))
)

var errTranscriptOverBudget = errors.New("compaction transcript exceeds estimated token budget")

type compactionTranscript struct {
	PreviousSummary string            `json:"previous_summary,omitempty"`
	Turns           []transcriptTurn  `json:"turns"`
	Continuation    *turnContinuation `json:"continuation,omitempty"`
}

type transcriptTurn struct {
	Turn
	Unfinished  bool   `json:"unfinished"`
	ToolHistory string `json:"tool_history,omitempty"`
}

type turnContinuation struct {
	Part  int  `json:"part"`
	Final bool `json:"final"`
}

// compactionBatch holds only the next group of turns and the rolling summary.
// Submitting a batch changes no stored state.
type compactionBatch struct {
	summarizer Summarizer
	summary    string
	turns      []transcriptTurn
	remaining  int64
	started    bool
}

func (b *compactionBatch) addTurn(ctx context.Context, turn StoredTurn) error {
	entry := transcriptTurn{Turn: turn.Turn, Unfinished: turn.Assistant == ""}
	// Reserve the status field using its longer spelling (false).
	cost := emptyTurnUnits + escapedTextUnits(entry.Assistant)
	if len(turn.ToolRounds) != 0 {
		messages := turnMessages(turn)
		if !entry.Unfinished {
			messages = messages[:len(messages)-1]
		}
		entry.User = messages[0].Content
		body, err := jsonv2.Marshal(messages[1:])
		if err != nil {
			return &sessionError{ErrCompaction, "encode tool history", err}
		}
		entry.ToolHistory = string(body)
		cost += toolHistoryField + escapedTextUnits(entry.ToolHistory)
	}
	cost += escapedTextUnits(entry.User)
	if len(b.turns) != 0 && cost+1 > b.remaining {
		if err := b.flush(ctx); err != nil {
			return err
		}
	}
	if len(b.turns) == 0 {
		var err error
		b.remaining, err = b.availableUnits(nil, nil)
		if err != nil {
			return err
		}
	} else {
		cost++ // Comma between turns.
	}
	if cost > b.remaining {
		return b.summarizeLongTurn(ctx, entry)
	}
	b.turns = append(b.turns, entry)
	b.remaining -= cost
	return nil
}

func (b *compactionBatch) flush(ctx context.Context) error {
	if len(b.turns) == 0 {
		return nil
	}
	if err := b.submit(ctx, b.turns, nil); err != nil {
		return err
	}
	clear(b.turns)
	b.turns = b.turns[:0]
	return nil
}

func (b *compactionBatch) summarizeLongTurn(ctx context.Context, turn transcriptTurn) error {
	for part := 1; ; part++ {
		continuation := turnContinuation{Part: part}
		fragment := [1]transcriptTurn{{Unfinished: turn.Unfinished}}
		// Measure the actual envelope with empty strings. Reserve space for
		// false, since true in the final part is one byte shorter.
		available, err := b.availableUnits(fragment[:], &continuation)
		if err != nil {
			return err
		}
		n, available := fittingJSONPrefix(turn.User, available)
		fragment[0].User, turn.User = turn.User[:n], turn.User[n:]
		if turn.User == "" && turn.ToolHistory != "" {
			n, remaining := fittingJSONPrefix(turn.ToolHistory, available-toolHistoryField)
			if n != 0 {
				fragment[0].ToolHistory, turn.ToolHistory = turn.ToolHistory[:n], turn.ToolHistory[n:]
				available = remaining
			}
		}
		if turn.User == "" && turn.ToolHistory == "" {
			n, _ := fittingJSONPrefix(turn.Assistant, available)
			fragment[0].Assistant, turn.Assistant = turn.Assistant[:n], turn.Assistant[n:]
		}
		if fragment[0].Turn == (Turn{}) && fragment[0].ToolHistory == "" {
			return &sessionError{ErrCompaction, "fit turn continuation", errTranscriptOverBudget}
		}
		continuation.Final = turn.Turn == (Turn{}) && turn.ToolHistory == ""
		if err := b.submit(ctx, fragment[:], &continuation); err != nil {
			return err
		}
		if continuation.Final {
			return nil
		}
	}
}

func (b *compactionBatch) availableUnits(turns []transcriptTurn, continuation *turnContinuation) (int64, error) {
	envelope, err := b.encode(turns, continuation)
	if err != nil {
		return 0, err
	}
	return compactionBatchUnits - estimateTextUnits(envelope), nil
}

func (b *compactionBatch) encode(turns []transcriptTurn, continuation *turnContinuation) (string, error) {
	// JSON v2 leaves characters such as <, > and & unescaped in this transcript.
	body, err := jsonv2.Marshal(compactionTranscript{
		PreviousSummary: b.summary, Turns: turns, Continuation: continuation,
	})
	if err != nil {
		return "", &sessionError{ErrCompaction, "encode transcript", err}
	}
	return string(body), nil
}

func (b *compactionBatch) submit(ctx context.Context, turns []transcriptTurn, continuation *turnContinuation) error {
	if err := ctx.Err(); err != nil {
		return &sessionError{ErrCompaction, "interrupted", err}
	}
	transcript, err := b.encode(turns, continuation)
	if err != nil {
		return err
	}
	if estimateMessage(transcript) > compactionBatchTokens {
		return &sessionError{ErrCompaction, "size transcript", errTranscriptOverBudget}
	}
	if !b.started {
		b.started = true
		reportCompaction(ctx, CompactionProgress{Phase: CompactionStarted})
	}
	if err := ctx.Err(); err != nil {
		return &sessionError{ErrCompaction, "interrupted", err}
	}
	next, err := b.summarizer.Summarize(ctx, transcript)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &sessionError{ErrCompaction, "interrupted", ctxErr}
	}
	if err != nil {
		return &sessionError{ErrCompaction, "summarize batch", err}
	}
	next, err = ValidateCompactionSummary(next)
	if err != nil {
		return &sessionError{ErrCompaction, "validate summary", err}
	}
	b.summary = next
	// A summary must leave room for any source rune in later continuations,
	// even with the longest part number.
	room, err := b.availableUnits([]transcriptTurn{{}}, &turnContinuation{Part: math.MaxInt})
	if err != nil {
		return err
	}
	if room < 2*tokenUnitsPerToken {
		return &sessionError{ErrCompaction, "fit summary in later batches", errTranscriptOverBudget}
	}
	return nil
}

func escapedTextUnits(text string) int64 {
	var units int64
	for _, r := range text {
		units += escapedRuneUnits(r)
	}
	return units
}

// Match default JSON string escaping, excluding the two surrounding quotes.
func escapedRuneUnits(r rune) int64 {
	switch r {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	default:
		if r < 0x20 {
			return 6 // A \u00XX escape.
		}
		return runeTokenUnits(r)
	}
}

func fittingJSONPrefix(text string, available int64) (int, int64) {
	for i, r := range text {
		cost := escapedRuneUnits(r)
		if cost > available {
			return i, available
		}
		available -= cost
	}
	return len(text), available
}
