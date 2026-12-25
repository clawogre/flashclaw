package conversation

import (
	"context"
	"errors"
)

// ErrRequestPrefixUnchanged means compaction could not shorten the prior history.
var ErrRequestPrefixUnchanged = errors.New("prior history could not be shortened")

// A queued /compact belongs to the batch just detached from the inbox. Only
// channel command parsing can mark it; model-visible text never triggers it.
type batchCompactKey struct{}
type prefixEditorKey struct{}
type batchCompact struct {
	pending bool
	report  func(error)
}

// WithBatchCompact binds a serial turn-local signal, not a second queue.
func WithBatchCompact(ctx context.Context, report func(error)) (context.Context, func()) {
	state := &batchCompact{report: report}
	return context.WithValue(ctx, batchCompactKey{}, state), func() { state.pending = true }
}

// WithPrefixEditor binds the provider's live wire transcript for one request.
func WithPrefixEditor(ctx context.Context, replace func([]Message) error) context.Context {
	return context.WithValue(ctx, prefixEditorKey{}, replace)
}

func applyBatchCompact(ctx context.Context) error {
	state, _ := ctx.Value(batchCompactKey{}).(*batchCompact)
	if state == nil || !state.pending {
		return nil
	}
	state.pending = false
	recovery, _ := ctx.Value(requestRecoveryKey{}).(requestRecovery)
	replace, _ := ctx.Value(prefixEditorKey{}).(func([]Message) error)
	var err error
	if recovery.compact == nil || replace == nil {
		err = ErrCompaction
	} else {
		var prefix []Message
		prefix, err = recovery.compact()
		if err == nil {
			err = replace(prefix)
		}
	}
	if ended := ctx.Err(); ended != nil {
		return ended
	}
	if state.report != nil {
		state.report(err)
	}
	// Encoding below decides whether the entire batch fits the original
	// transcript when compression failed. Do not drain the inbox a second time.
	return nil
}

type requestRecoveryKey struct{}

type requestRecovery struct {
	boundary int
	compact  func() ([]Message, error)
}

// ModelPrefixRecovery returns the original current-message boundary and a
// replacement callback for the historical prefix. Each successful recovery can
// be followed by a new one on a later tool round. Standalone models have no callback.
func ModelPrefixRecovery(ctx context.Context, messageCount int) (int, func() ([]Message, error)) {
	if recovery, ok := ctx.Value(requestRecoveryKey{}).(requestRecovery); ok && recovery.boundary >= 0 && (recovery.boundary == messageCount-1 || recovery.boundary == messageCount) {
		return recovery.boundary, recovery.compact
	}
	return messageCount, nil
}

func (s *Session) withRequestRecovery(ctx context.Context, id int64, text string, boundary int, memory []Message) context.Context {
	return context.WithValue(ctx, requestRecoveryKey{}, requestRecovery{
		boundary: boundary,
		compact: func() ([]Message, error) {
			state, err := s.loadPriorContext(ctx, id)
			if err != nil {
				return nil, err
			}
			result, err := s.compact(ctx, state, false, "request_prefix_recovery")
			if err != nil {
				return nil, err
			}
			if result.Outcome != CompactionApplied {
				return nil, ErrRequestPrefixUnchanged
			}
			messages, err := s.rebuildReplyMessages(ctx, id, text)
			if err != nil {
				return nil, err
			}
			return append(append([]Message(nil), memory...), messages[:len(messages)-1]...), nil
		},
	})
}
