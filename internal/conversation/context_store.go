package conversation

import "context"

// ContextState is a snapshot for one conversation. The summary covers turns
// through ThroughID. Raw turns in the snapshot have IDs in (ThroughID, LastID].
type ContextState struct {
	ThroughID int64
	Summary   string
	LastID    int64
}

type StoredTurn struct {
	ID int64
	Turn
}

// ContextStore stores active context and immutable turn history.
type ContextStore interface {
	LoadContext(ctx context.Context, key Key) (ContextState, error)
	// OldestTurns and NewestTurns read (afterID, lastID] in ascending and
	// descending ID order respectively. A positive limit bounds the page.
	// A short page means the interval has been exhausted.
	OldestTurns(ctx context.Context, key Key, afterID, lastID int64, limit int) ([]StoredTurn, error)
	NewestTurns(ctx context.Context, key Key, afterID, lastID int64, limit int) ([]StoredTurn, error)
	// SaveCompaction saves a nonempty summary and advances the boundary to a
	// scoped turn in the snapshot.
	// The expected state must come from LoadContext for the same key.
	// Appends after the snapshot do not invalidate it.
	// It returns false if the expected boundary or summary has changed, or
	// if throughID does not identify a turn in this conversation.
	SaveCompaction(ctx context.Context, key Key, expected ContextState, throughID int64, summary string) (bool, error)
	// ResetContext clears the summary and moves the boundary to the latest
	// turn for the key, or zero when the conversation is empty.
	ResetContext(ctx context.Context, key Key) error
	Append(ctx context.Context, key Key, turn Turn) error
}
