package conversation

import (
	"context"
	"slices"
)

// ContextState is a snapshot for one conversation. The summary covers turns
// through ThroughID. Raw turns in the snapshot have IDs in (ThroughID, LastID].
type ContextState struct {
	ThroughID int64
	Summary   string
	LastID    int64
	// EpochID and StableID retain the compaction snapshot when LastID is narrowed.
	EpochID, StableID int64
}

type StoredTurn struct {
	ID int64
	Turn
	// State overrides legacy inference from the final answer and tool results.
	State        string
	ImageIDs     []string
	ImageGroupID string
	ToolRounds   []StoredToolRound
	// Inputs preserves individual boundaries when a later input has images.
	Inputs            []StoredTurnInput
	MemoryReplyTarget string
}

// StoredTurnInput is one user input at its position among tool rounds.
type StoredTurnInput struct {
	Text            string
	ImageIDs        []string
	ImageGroupID    string
	AfterToolRounds int
}

// Unfinished reports whether the turn ended without a final answer or terminal result.
func (t StoredTurn) Unfinished() bool {
	if t.State != "" {
		return t.State == "running" || t.State == "unfinished"
	}
	if t.Assistant != "" {
		return false
	}
	if len(t.ToolRounds) == 0 {
		return true
	}
	// The successful terminal result is the completion record for a silent turn.
	return !slices.ContainsFunc(t.ToolRounds[len(t.ToolRounds)-1].Calls, func(call RecordedToolCall) bool {
		return call.Name == "do_nothing" && call.HistoryResult() == `{"status":"handled"}`
	})
}

// ContextStore stores active context and turn history. A reply can update
// its own row until finished.
type ContextStore interface {
	// BeginUserTurn saves the initial structured input and returns the unfinished turn ID.
	BeginUserTurn(ctx context.Context, key Key, input UserInput, target string) (int64, error)
	// BeginGroupImageTurn saves ordered images and an optional album ID on the initial input.
	BeginGroupImageTurn(ctx context.Context, key Key, body, target string, ids []string, group string) (int64, error)
	// AddUserInputs atomically appends a structured batch to the scoped unfinished turn.
	AddUserInputs(ctx context.Context, key Key, id int64, inputs []UserInput) error
	// FinishTurn records a nonblank assistant answer on the scoped unfinished turn.
	FinishTurn(ctx context.Context, key Key, id int64, answer string) error
	FinishSilentTurn(ctx context.Context, key Key, id int64) error
	FinalizeUnfinishedEpochTurn(ctx context.Context, key Key, id int64) error
	// SaveToolRound records the ordered calls and the current input boundary in
	// the scoped unfinished turn in one transaction.
	SaveToolRound(ctx context.Context, key Key, turnID int64, text string, calls []ToolCall) (int64, error)
	// SaveToolResultImages records the output and any image references once by call position.
	SaveToolResultImages(ctx context.Context, key Key, turnID, roundID int64, position int, output string, ids []string) error
	LoadContext(ctx context.Context, key Key) (ContextState, error)
	// OldestTurns and NewestTurns read (afterID, lastID] in ascending and
	// descending ID order respectively. A positive limit bounds the page.
	// A short page means the interval has been exhausted. Tool rounds and calls
	// are returned in their original order within each turn.
	OldestTurns(ctx context.Context, key Key, afterID, lastID int64, limit int) ([]StoredTurn, error)
	NewestTurns(ctx context.Context, key Key, afterID, lastID int64, limit int) ([]StoredTurn, error)
	// SaveCompaction saves a nonempty summary and advances the boundary to a
	// scoped turn in the snapshot.
	// The expected state must come from LoadContext for the same key, with
	// LastID optionally narrowed to exclude a newer part of the history.
	// Turns begun after the snapshot do not invalidate it.
	// It returns false if the expected boundary or summary has changed, or
	// if throughID does not identify a turn in this conversation.
	SaveCompaction(ctx context.Context, key Key, expected ContextState, throughID int64, summary string) (bool, error)
	// ResetContext clears the summary and moves the boundary to the latest
	// turn for the key, or zero when the conversation is empty. Stores with
	// timers clear the schedules and pending events in the same operation.
	// Stores with shell jobs clear pending completions and advance the topic's
	// shell session in the same operation.
	ResetContext(ctx context.Context, key Key) error
}
