package model

import (
	"context"
	"errors"
	"maps"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

// RequestPrefixRecovery allows one local recovery per tool round, not per
// serialization attempt. Once prior history cannot shrink, do not try again.
type RequestPrefixRecovery struct {
	compact, available func() ([]conversation.Message, error)
}

func NewRequestPrefixRecovery(compact func() ([]conversation.Message, error)) *RequestPrefixRecovery {
	r := &RequestPrefixRecovery{}
	if compact != nil {
		r.compact = func() ([]conversation.Message, error) {
			prefix, err := compact()
			if errors.Is(err, conversation.ErrRequestPrefixUnchanged) {
				r.compact = nil
			}
			return prefix, err
		}
		r.NextToolRound()
	}
	return r
}

func (r *RequestPrefixRecovery) NextToolRound() { r.available = r.compact }

func (r *RequestPrefixRecovery) Encode(ctx context.Context, encode func() ([]byte, error), replace func([]conversation.Message) error) ([]byte, error) {
	return EncodeWithPrefixRecovery(ctx, encode, &r.available, replace)
}

// EncodeWithPrefixRecovery retries serialization after replacing only the
// prior-history prefix. It never retries a transport error.
func EncodeWithPrefixRecovery(ctx context.Context, encode func() ([]byte, error), recoverPrefix *func() ([]conversation.Message, error), replace func([]conversation.Message) error) ([]byte, error) {
	body, err := encode()
	if *recoverPrefix == nil || (!IsLocalImageOverflow(err) && !errors.Is(err, conversation.ErrTickerRequestRoom)) {
		return body, err
	}
	reason := "image_request_over_budget"
	if errors.Is(err, conversation.ErrTickerRequestRoom) {
		reason = "timer_event_request_room"
	}
	fields := []zap.Field{zap.String("reason", reason), zap.Error(err)}
	servicelog.Debug(ctx, "model request prefix recovery started", append(fields, conversation.RequestBudgetLogFields(err)...)...)
	recover := *recoverPrefix
	*recoverPrefix = nil
	prefix, recoveryErr := recover()
	if recoveryErr == nil {
		recoveryErr = replace(prefix)
	}
	if recoveryErr != nil {
		servicelog.Debug(ctx, "model request prefix recovery finished", zap.String("reason", reason), zap.Bool("success", false), zap.Error(recoveryErr))
		if errors.Is(err, conversation.ErrTickerRequestRoom) {
			if errors.Is(recoveryErr, conversation.ErrRequestPrefixUnchanged) {
				return body, err
			}
			return nil, recoveryErr
		}
		return nil, errors.Join(err, recoveryErr)
	}
	body, err = encode()
	fields = []zap.Field{zap.String("reason", reason), zap.Bool("success", err == nil), zap.Int("rebuilt_bytes", len(body)), zap.Error(err)}
	servicelog.Debug(ctx, "model request prefix recovery finished", append(fields, conversation.RequestBudgetLogFields(err)...)...)
	return body, err
}

// ReplaceImageIndexes keeps image parts attached to their retained wire items.
func ReplaceImageIndexes[T any](old, replacement map[int]T, oldBoundary, newBoundary int) map[int]T {
	indexes := make(map[int]T, len(old)+len(replacement))
	maps.Copy(indexes, replacement)
	for index, value := range old {
		if index >= oldBoundary {
			indexes[newBoundary+index-oldBoundary] = value
		}
	}
	return indexes
}
