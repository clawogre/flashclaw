package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"go.uber.org/zap"
)

type summaryOperation struct {
	outcome     string
	submissions int
	attempts    int
	elapsed     time.Duration
}

type summaryDelivery struct {
	segments, activities, dropped int
	send, edit                    summaryOperation
	finish                        string
	compactionCompletionAttempted bool
}

// Keep a bounded snapshot even if the finish budget expires with an API call
// still running. The mutex never covers a network call or logging.
type summaryTelemetry struct {
	mu       sync.Mutex
	delivery summaryDelivery
}

func newSummaryTelemetry() *summaryTelemetry {
	return &summaryTelemetry{delivery: summaryDelivery{
		send: summaryOperation{outcome: "not_attempted"},
		edit: summaryOperation{outcome: "not_attempted"},
	}}
}

func (t *summaryTelemetry) receive(activity bool) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if activity {
		t.delivery.activities++
		return t.delivery.activities
	}
	t.delivery.segments++
	return t.delivery.segments
}

func (t *summaryTelemetry) dropLine() {
	t.mu.Lock()
	t.delivery.dropped++
	t.mu.Unlock()
}

func (t *summaryTelemetry) submitted(op *summaryOperation) {
	t.mu.Lock()
	defer t.mu.Unlock()
	op.submissions++
	op.outcome = "pending"
}

func (t *summaryTelemetry) begin(op *summaryOperation, compactionComplete bool) func() {
	start := time.Now()
	t.mu.Lock()
	t.delivery.compactionCompletionAttempted = t.delivery.compactionCompletionAttempted || compactionComplete
	op.attempts++
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		op.elapsed += time.Since(start)
		t.mu.Unlock()
	}
}

func (t *summaryTelemetry) finishOperation(op *summaryOperation, err error, success string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	op.outcome = telegramRequestOutcome(err, err == nil, success)
}

func (t *summaryTelemetry) snapshot(finish string) summaryDelivery {
	t.mu.Lock()
	defer t.mu.Unlock()
	result := t.delivery
	result.finish = finish
	return result
}

func telegramRequestOutcome(err error, valid bool, success string) string {
	if err == nil {
		if !valid {
			return "invalid_response"
		}
		return success
	}
	var netErr net.Error
	switch {
	case errors.Is(err, errTelegramUnconfirmed):
		return "invalid_response"
	case errors.Is(err, errTelegramOutboxFull):
		return "queue_full"
	case errors.Is(err, errTelegramRetryWindow):
		return "retry_window_exhausted"
	case errors.Is(err, errTelegramSuperseded):
		return "superseded"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	var badJSON *json.SyntaxError
	var badType *json.UnmarshalTypeError
	if errors.As(err, &badJSON) || errors.As(err, &badType) {
		return "invalid_response"
	}
	if _, ok := errors.AsType[*bot.TooManyRequestsError](err); ok {
		return "rate_limited"
	}
	var migrate *bot.MigrateError
	switch {
	case errors.Is(err, bot.ErrorBadRequest), errors.Is(err, bot.ErrorForbidden), errors.Is(err, bot.ErrorUnauthorized),
		errors.Is(err, bot.ErrorNotFound), errors.Is(err, bot.ErrorConflict), errors.As(err, &migrate),
		strings.HasPrefix(err.Error(), "error response from telegram for method "):
		// The SDK uses an untyped error for unrecognized API status codes.
		return "api_error"
	default:
		return "transport_error"
	}
}

func (d summaryDelivery) log(logger *zap.Logger) {
	level := zap.InfoLevel
	if d.dropped > 0 || d.finish == "timeout" || (d.send.outcome != "not_attempted" && d.send.outcome != "sent") ||
		(d.edit.outcome != "not_attempted" && d.edit.outcome != "edited") {
		level = zap.WarnLevel
	}
	logger.Log(level, "Telegram reasoning summary",
		zap.Int("segments_received", d.segments), zap.Int("operations_received", d.activities), zap.Int("lines_dropped_queue_full", d.dropped),
		zap.String("send_outcome", d.send.outcome), zap.Int("send_submissions", d.send.submissions), zap.Int("send_attempts", d.send.attempts), zap.Int64("send_elapsed_ms", d.send.elapsed.Milliseconds()),
		zap.String("edit_outcome", d.edit.outcome), zap.Int("edit_submissions", d.edit.submissions), zap.Int("edit_attempts", d.edit.attempts), zap.Int64("edit_elapsed_ms", d.edit.elapsed.Milliseconds()),
		zap.String("finish_outcome", d.finish),
	)
}
