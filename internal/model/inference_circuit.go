package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
)

const (
	inferenceFailureWindow = 5 * time.Minute
	inferenceTripCount     = 11
	inferencePause         = 30 * time.Minute
)

// InferencePausedError is a local refusal, not a provider error or a failure
// to count. It contains no request, provider, or transport data.
type InferencePausedError struct {
	Failures int
	ResumeAt time.Time
}

var beijingTime = time.FixedZone("UTC+08", 8*60*60)

func (e *InferencePausedError) Error() string {
	return fmt.Sprintf("模型调用已暂停：5 分钟内累计失败 %d 次，预计北京时间 %s 恢复。",
		e.Failures, e.ResumeAt.In(beijingTime).Format("01-02 15:04:05"))
}

// LocalInferenceExplanation exposes only a known, safe local explanation.
// Do not fall back to err.Error(), which may contain unrelated private data.
func LocalInferenceExplanation(err error) string {
	if paused, ok := errors.AsType[*InferencePausedError](err); ok {
		return paused.Error()
	}
	return ""
}

// InferenceCircuit is shared by every model constructed for the service.
// Its state is process-local and is not restored at startup.
type InferenceCircuit struct {
	log *zap.Logger

	mu       sync.Mutex
	epoch    uint64 // changes at each trip, invalidating earlier results
	failures []time.Time
	openedAt time.Time
}

func NewInferenceCircuit(log *zap.Logger) *InferenceCircuit {
	if log != nil {
		log.Info("LLM circuit initialized", zap.String("reason", "process_start"))
	}
	return &InferenceCircuit{log: log}
}

func (c *InferenceCircuit) admit() (uint64, error) {
	c.mu.Lock()
	resumed := c.resumeLocked(time.Now())
	epoch, opened := c.epoch, c.openedAt
	c.mu.Unlock()
	c.logResume(resumed)
	if !opened.IsZero() {
		return 0, &InferencePausedError{Failures: inferenceTripCount, ResumeAt: opened.Add(inferencePause)}
	}
	return epoch, nil
}

func (c *InferenceCircuit) resumeLocked(now time.Time) time.Time {
	opened := c.openedAt
	if opened.IsZero() || now.Before(opened.Add(inferencePause)) {
		return time.Time{}
	}
	c.openedAt = time.Time{}
	return opened
}

func (c *InferenceCircuit) logResume(opened time.Time) {
	if !opened.IsZero() && c.log != nil {
		c.log.Info("LLM circuit resumed", zap.String("reason", "cooldown_elapsed"),
			zap.Time("opened_at", opened), zap.Time("resumed_at", opened.Add(inferencePause)), zap.Int("failures", inferenceTripCount))
	}
}

func (c *InferenceCircuit) recordFailure(epoch uint64, reason string) {
	c.mu.Lock()
	if c.epoch != epoch || !c.openedAt.IsZero() {
		c.mu.Unlock()
		return
	}
	now := time.Now()
	cutoff := now.Add(-inferenceFailureWindow)
	old := 0
	for old < len(c.failures) && !c.failures[old].After(cutoff) {
		old++
	}
	c.failures = append(append(c.failures[:0], c.failures[old:]...), now)
	if len(c.failures) < inferenceTripCount {
		c.mu.Unlock()
		return
	}
	c.failures = c.failures[:0]
	c.openedAt = now
	c.epoch++
	openedEpoch := c.epoch
	c.mu.Unlock()

	if c.log != nil {
		c.log.Warn("LLM circuit opened", zap.String("reason", "failure_threshold"), zap.String("trigger_kind", reason),
			zap.Time("opened_at", now), zap.Time("resume_at", now.Add(inferencePause)), zap.Int("failures", inferenceTripCount))
		// Also report recovery if there are no callers at the deadline.
		time.AfterFunc(time.Until(now.Add(inferencePause)), func() {
			c.mu.Lock()
			var resumed time.Time
			if c.epoch == openedEpoch {
				resumed = c.resumeLocked(time.Now())
			}
			c.mu.Unlock()
			c.logResume(resumed)
		})
	}
}

func (c *InferenceCircuit) canRetry(epoch uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch == epoch && c.openedAt.IsZero()
}

// InferenceSequence owns the successive attempts of one provider operation.
// Each attempt starts before preparation and ends before tools or retry waits.
// Only the actual provider call borrows it; nested summaries start their own.
// A sequence belongs to a single turn goroutine, unlike its shared circuit.
type InferenceSequence struct {
	circuit       *InferenceCircuit
	epoch         uint64
	active        bool
	sent          bool
	handoffFailed bool

	retryUsed  bool
	retryError error
}

func (c *InferenceCircuit) Sequence() InferenceSequence { return InferenceSequence{circuit: c} }

// Begin opens an attempt before credentials or encoding. Re-entering the
// first round after shared preparation does not start a second attempt.
func (s *InferenceSequence) Begin(ctx context.Context) error {
	if s.circuit == nil || s.active {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	epoch, err := s.circuit.admit()
	if err == nil {
		s.epoch, s.active = epoch, true
		s.sent, s.handoffFailed = false, false
	}
	return err
}

// PrepareContinuation settles failed wire preflight for the next request. It
// must run even with an open circuit: the preceding response already allowed
// the tools, and only admission for the next inference can be refused. A
// successful preflight neither sends nor settles that next inference.
func (s *InferenceSequence) PrepareContinuation(ctx context.Context, encode func() ([]byte, error)) ([]byte, error) {
	preflight := s.circuit.Sequence()
	_ = preflight.Begin(ctx) // Observe failures only while the circuit is accepting work.
	body, err := encode()
	return body, preflight.Finish(ctx, err)
}

// Finish settles the active attempt exactly once. A second call on function
// exit is harmless, letting early returns share the same accounting path.
func (s *InferenceSequence) Finish(ctx context.Context, err error) error {
	_, refused := errors.AsType[*InferencePausedError](err)
	if s.active {
		s.active = false
		if err != nil && !refused && !s.handoffFailed && (s.sent || isModelPreparationFailure(ctx, err)) {
			s.circuit.recordFailure(s.epoch, inferenceFailureKind(ctx, err, s.sent))
		}
	}
	if refused && s.retryError != nil {
		// A pre-existing 429 retry policy never replaces the real response
		// with a refusal for a retry that was not sent.
		return s.retryError
	}
	return err
}

// FinishInterrupted preserves the existing caller-facing interruption while
// settling an independent failure observed before the interruption masked it.
func (s *InferenceSequence) FinishInterrupted(ctx context.Context, observed, interruption error) error {
	if observed == nil {
		observed = interruption
	}
	_ = s.Finish(ctx, observed)
	return interruption
}

func isModelPreparationFailure(ctx context.Context, err error) bool {
	// A nested summary owns its own result. History failures and wakes
	// without a usable timer batch are not model preparation failures.
	return !errors.Is(err, conversation.ErrCompaction) && !errors.Is(err, conversation.ErrHistory) &&
		!errors.Is(err, conversation.ErrTickerNoEvents) && !errors.Is(err, conversation.ErrTickerRequestRoom) &&
		!inferenceCallerCanceled(ctx, err)
}

func inferenceCallerCanceled(ctx context.Context, err error) bool {
	return errors.Is(err, conversation.ErrShutdown) || ctx.Err() == context.Canceled && errors.Is(err, context.Canceled)
}

func inferenceFailureKind(ctx context.Context, err error, sent bool) string {
	if d, ok := InferenceFailureDiagnostic(err); ok {
		if d.Problem != "" {
			return string(d.Problem)
		}
		return string(d.Stage)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if inferenceCallerCanceled(ctx, err) {
		return "caller_canceled"
	}
	if !sent {
		return "preparation"
	}
	return "request_failed"
}

// Retry applies the existing 429 policy only after Finish. If the failure
// opened the circuit, or a peer opened it first, return the original error
// without waiting. Begin and dispatch still check again on the next attempt.
func (s *InferenceSequence) Retry(ctx context.Context, err error) bool {
	if err == nil {
		s.retryError = nil
	} else if s.circuit != nil && !s.circuit.canRetry(s.epoch) {
		return false
	}
	if RetryRejected(ctx, err, &s.retryUsed) {
		s.retryError = err
		return true
	}
	return false
}

type inferenceSequenceKey struct{}
type inferenceHTTPKey struct{}

func (s *InferenceSequence) Transport(ctx context.Context) context.Context {
	if !s.active {
		return ctx
	}
	return context.WithValue(ctx, inferenceSequenceKey{}, s)
}

// DispatchInference grants the permit before the existing durable handoff.
// A refusal cannot acknowledge inputs or claim a timer event. Once admitted,
// the circuit cannot revoke the permit, and no lock spans the handoff or I/O.
func DispatchInference(ctx context.Context) (context.Context, func(), error) {
	s, _ := ctx.Value(inferenceSequenceKey{}).(*InferenceSequence)
	if s == nil || ctx.Err() != nil {
		return conversation.DispatchModelRequest(ctx)
	}
	epoch, err := s.circuit.admit()
	if err != nil {
		return nil, nil, err
	}
	s.epoch = epoch
	work, release, err := conversation.DispatchModelRequest(ctx)
	if err != nil {
		s.handoffFailed = !errors.Is(err, context.DeadlineExceeded)
		return work, release, err
	}
	return context.WithValue(work, inferenceHTTPKey{}, &s.sent), release, nil
}

// DoInferenceHTTP marks the handoff to the HTTP client, not just permission
// to send. Calls for credentials/metadata do not carry a dispatch permit and
// retain their existing behavior. The caller must have built the request.
func DoInferenceHTTP(client *http.Client, req *http.Request) (*http.Response, error) {
	if sent, _ := req.Context().Value(inferenceHTTPKey{}).(*bool); sent != nil {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		*sent = true
	}
	return client.Do(req)
}
