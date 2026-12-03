package tracing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/diskfifo"
)

const (
	retryWindow   = 5 * time.Minute
	maxRetryDelay = 30 * time.Second
)

// The uploader returns this only for a known field-size rejection, not for a
// generic write failure. A field-size rejection never enters the retry FIFO.
var errRawTraceFieldTooLarge = errors.New("Langfuse trace field too large")

type deliveryQueue interface {
	Take(context.Context) ([]byte, error)
	PutBack([]byte) error
}

// runRawDelivery is a single consumer. The serialized row includes its stable
// observation ID; it is never changed or regenerated on retry. Only the row,
// not the attempt state, is put back. Canceling an in-flight attempt is not a
// durability guarantee.
func runRawDelivery(ctx context.Context, queue deliveryQueue, upload func(context.Context, []byte) error, log *zap.Logger) {
	type retry struct {
		until      time.Time
		delay      time.Duration
		diagnostic exportDiagnostic
	}
	retries := make(map[[sha256.Size]byte]retry)
	logExpired := func(key [sha256.Size]byte, diagnostic exportDiagnostic) {
		fields := []zap.Field{zap.String("row_sha256", hex.EncodeToString(key[:])), zap.String("reason", diagnostic.reason)}
		if diagnostic.httpStatus != 0 {
			fields = append(fields, zap.Int("http_status", diagnostic.httpStatus))
		}
		log.Error("Langfuse upload retry window expired", fields...)
	}
	for ctx.Err() == nil {
		row, err := queue.Take(ctx)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, diskfifo.ErrDrained) {
				log.Error("Langfuse queue read failed", zap.String("reason", "disk_queue_error"))
			}
			return
		}
		key := sha256.Sum256(row)
		state := retries[key]
		if !state.until.IsZero() && !time.Now().Before(state.until) {
			logExpired(key, state.diagnostic)
			delete(retries, key)
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, exportTimeout)
		if !state.until.IsZero() && time.Until(state.until) < exportTimeout {
			cancel()
			attempt, cancel = context.WithDeadline(ctx, state.until)
		}
		var status int
		err = upload(context.WithValue(attempt, exportAttemptKey{}, &status), row)
		cancel()
		switch {
		case err == nil:
			delete(retries, key)
			continue
		case errors.Is(err, errRawTraceFieldTooLarge):
			log.Error("Langfuse trace did not fit in one field", zap.String("row_sha256", hex.EncodeToString(key[:])))
			delete(retries, key)
			continue
		case ctx.Err() != nil:
			if queue.PutBack(row) != nil {
				log.Error("Langfuse retry enqueue failed")
			}
			return
		}
		if state.until.IsZero() {
			state = retry{until: time.Now().Add(retryWindow), delay: time.Second}
		}
		state.diagnostic = classifyExportFailure(err, status)
		if !time.Now().Before(state.until) {
			logExpired(key, state.diagnostic)
			delete(retries, key)
			continue
		}
		if err := queue.PutBack(row); err != nil {
			log.Error("Langfuse retry enqueue failed", zap.String("row_sha256", hex.EncodeToString(key[:])), zap.String("reason", "disk_queue_error"))
			delete(retries, key)
			continue
		}
		wait := min(state.delay, time.Until(state.until))
		state.delay = min(2*state.delay, maxRetryDelay)
		retries[key] = state
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}
