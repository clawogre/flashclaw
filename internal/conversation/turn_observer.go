package conversation

import "context"

type turnObserverKey struct{}

type TurnPhase uint8

const (
	TurnPersistence TurnPhase = iota + 1
	TurnAttachment
	TurnModel
)

// TurnObserver observes reply boundaries without receiving conversation content.
type TurnObserver struct {
	Phase   func(TurnPhase) func()
	TurnRow func(int64)
}

func WithTurnObserver(ctx context.Context, observer TurnObserver) context.Context {
	return context.WithValue(ctx, turnObserverKey{}, observer)
}

func observeTurnRow(ctx context.Context, rowID int64) {
	if observer, _ := ctx.Value(turnObserverKey{}).(TurnObserver); observer.TurnRow != nil {
		observer.TurnRow(rowID)
	}
}

func observeTurnPhase(ctx context.Context, phase TurnPhase) func() {
	if observer, _ := ctx.Value(turnObserverKey{}).(TurnObserver); observer.Phase != nil {
		return observer.Phase(phase)
	}
	return func() {}
}

func observeTurnPersistence(ctx context.Context) func() {
	return observeTurnPhase(ctx, TurnPersistence)
}
