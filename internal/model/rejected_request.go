package model

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"flashclaw/internal/conversation"
)

// A concrete 429 HTTP response is different from a broken connection or an
// in-stream error. Only the former may enter the next request checkpoint.
type rejectedRequest struct {
	cause error
	delay time.Duration
}

func (e *rejectedRequest) Error() string { return e.cause.Error() }
func (e *rejectedRequest) Unwrap() error { return e.cause }

func MarkHTTPRejection(resp *http.Response, cause error) error {
	if cause == nil || resp.StatusCode != http.StatusTooManyRequests {
		return cause
	}
	delay := time.Second
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if seconds, err := strconv.ParseUint(raw, 10, 32); err == nil {
			delay = time.Duration(seconds) * time.Second
		} else if at, err := http.ParseTime(raw); err == nil {
			delay = max(0, time.Until(at))
		} else {
			return cause
		}
	}
	// Don't pin the conversation or retry earlier than the service requested.
	if delay > time.Minute {
		return cause
	}
	return &rejectedRequest{cause, delay}
}

// RetryRejected allows at most one retry of a wire round, preserving its
// already-built transcript (including tool results) and collecting new input
// before re-encoding. A valid response resets the allowance for a later round.
func RetryRejected(ctx context.Context, err error, used *bool) bool {
	if err == nil {
		*used = false
		return false
	}
	if *used || !conversation.HasFollowUpSource(ctx) {
		return false
	}
	e, ok := errors.AsType[*rejectedRequest](err)
	if !ok {
		return false
	}
	*used = true
	timer := time.NewTimer(e.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}
