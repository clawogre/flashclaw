package telegram

import (
	"context"
	"errors"

	"github.com/go-telegram/bot"
)

// pollingFailureReason returns a fixed log value; SDK errors may carry secrets.
func pollingFailureReason(err error) string {
	var rateLimit *bot.TooManyRequestsError
	switch {
	case errors.Is(err, context.DeadlineExceeded), hasPollingTimeout(err):
		return "timeout"
	case errors.Is(err, bot.ErrorUnauthorized):
		return "unauthorized"
	case errors.Is(err, bot.ErrorConflict):
		return "conflict"
	case errors.As(err, &rateLimit):
		return "rate_limited"
	default:
		return "unknown"
	}
}

// A wrapper such as url.Error can report Timeout false even when a deeper
// error reports true. Check the wrapped errors as well.
func hasPollingTimeout(err error) bool {
	for err != nil {
		if timeout, ok := err.(interface{ Timeout() bool }); ok && timeout.Timeout() {
			return true
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, cause := range joined.Unwrap() {
				if hasPollingTimeout(cause) {
					return true
				}
			}
			return false
		}
		err = errors.Unwrap(err)
	}
	return false
}
