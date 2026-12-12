package conversation

import (
	"context"
	"errors"
)

// ErrRequestPrefixUnchanged means compaction could not shorten the prior history.
var ErrRequestPrefixUnchanged = errors.New("prior history could not be shortened")

type requestRecoveryKey struct{}

type requestRecovery struct {
	boundary int
	compact  func() ([]Message, error)
}

// ModelPrefixRecovery returns the original current-message boundary and a
// replacement callback for the historical prefix. Providers consume it once
// per call. Standalone models have no callback.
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
