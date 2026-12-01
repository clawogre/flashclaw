package tracing

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

const (
	exportQueueSize   = 32
	maxBatchSpans     = 8
	maxExportBytes    = 3 << 20
	exportTimeout     = 2 * time.Second
	reportInterval    = 30 * time.Second
	archiveQueueLimit = 32 << 20
)

// exportQueue keeps overflow observable without logging raw exporter errors,
// which may embed URLs or response bodies. Only its worker does I/O.
type exportQueue struct {
	spans              chan queuedSpan
	done               chan struct{}
	cancel             context.CancelFunc
	logger             *zap.Logger
	mu                 sync.RWMutex
	closed             bool
	dropped            atomic.Uint64
	failed             atomic.Uint64
	omitted            atomic.Uint64
	lastPayloadLoss    atomic.Value
	archive            *payloadArchive
	archiveUnavailable string
	pending            map[trace.SpanID][]archivePayload
	archiveBytes       int
}

type queuedSpan struct {
	span     sdktrace.ReadOnlySpan
	flushed  chan struct{}
	archives []archivePayload
}

type archivePayload struct {
	side string
	body []byte
}

func newExportQueue(exporter sdktrace.SpanExporter, logger *zap.Logger, archive *payloadArchive, unavailable string) *exportQueue {
	ctx, cancel := context.WithCancel(context.Background())
	q := &exportQueue{spans: make(chan queuedSpan, exportQueueSize), done: make(chan struct{}), cancel: cancel, logger: logger,
		archive: archive, archiveUnavailable: unavailable, pending: make(map[trace.SpanID][]archivePayload)}
	go q.run(ctx, exporter)
	return q
}

func (*exportQueue) OnStart(context.Context, sdktrace.ReadWriteSpan) {}

// Reserve sanitized data until End hands the finished SDK span to OnEnd.
// Archive bodies stay out of SDK attributes and have their own memory budget.
func (q *exportQueue) reserveArchive(id trace.SpanID, side string, body []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || len(body) > archiveQueueLimit-q.archiveBytes {
		return false
	}
	q.pending[id] = append(q.pending[id], archivePayload{side, body})
	q.archiveBytes += len(body)
	return true
}

func (q *exportQueue) releaseArchivesLocked(payloads []archivePayload) {
	for _, p := range payloads {
		q.archiveBytes -= len(p.body)
	}
}

func (q *exportQueue) notePayloadLoss(reason string) {
	q.lastPayloadLoss.Store(reason)
	q.omitted.Add(1)
}

func (q *exportQueue) OnEnd(span sdktrace.ReadOnlySpan) {
	q.mu.Lock()
	defer q.mu.Unlock()
	id := span.SpanContext().SpanID()
	payloads := q.pending[id]
	delete(q.pending, id)
	if !q.closed {
		select {
		case q.spans <- queuedSpan{span: span, archives: payloads}:
			return
		default:
		}
	}
	q.releaseArchivesLocked(payloads)
	q.dropped.Add(1)
}

func (q *exportQueue) Shutdown(ctx context.Context) error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		for _, payloads := range q.pending {
			q.releaseArchivesLocked(payloads)
		}
		clear(q.pending)
		close(q.spans)
	}
	q.mu.Unlock()
	select {
	case <-q.done:
		return nil
	case <-ctx.Done():
		q.cancel()
		return ctx.Err()
	}
}

func (q *exportQueue) ForceFlush(ctx context.Context) error {
	// A barrier in the queue lets concurrent producers keep their nonblocking policy.
	flushed := make(chan struct{})
	q.mu.RLock()
	if q.closed {
		q.mu.RUnlock()
		return nil
	}
	select {
	case q.spans <- queuedSpan{flushed: flushed}:
		q.mu.RUnlock()
	default:
		q.mu.RUnlock()
		return errors.New("model trace queue is full")
	}
	select {
	case <-flushed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type archivedSpan struct {
	sdktrace.ReadOnlySpan
	attrs []attribute.KeyValue
}

func (s archivedSpan) Attributes() []attribute.KeyValue { return s.attrs }

func (q *exportQueue) persistArchives(ctx context.Context, item queuedSpan) sdktrace.ReadOnlySpan {
	span := item.span
	if len(item.archives) == 0 {
		return span
	}
	defer func() {
		q.mu.Lock()
		q.releaseArchivesLocked(item.archives)
		q.mu.Unlock()
	}()
	if ctx.Err() != nil {
		return span // The worker drops this span when it shuts down.
	}
	attrs := slices.Clone(span.Attributes())
	sc := span.SpanContext()
	for _, p := range item.archives {
		prefix := metadata + p.side
		ref := sc.TraceID().String() + "-" + sc.SpanID().String() + "-" + p.side + ".json"
		digest, reason := q.archive.store(ctx, ref, p.body)
		if reason != "" {
			lossKey := attribute.Key(prefix + "_loss")
			if !slices.ContainsFunc(attrs, func(a attribute.KeyValue) bool { return a.Key == lossKey }) {
				q.notePayloadLoss(reason)
			} else {
				q.lastPayloadLoss.Store(reason)
			}
			attrs = append(attrs, lossKey.String(reason))
			continue
		}
		attrs = append(attrs, attribute.String(prefix+"_archive_ref", ref), attribute.String(prefix+"_archive_sha256", digest))
	}
	set := attribute.NewSet(attrs...)
	return archivedSpan{span, set.ToSlice()}
}

func (q *exportQueue) run(ctx context.Context, exporter sdktrace.SpanExporter) {
	defer close(q.done)
	defer q.cancel()
	var lastReport time.Time
	var lastFailure exportDiagnostic
	var reported [3]uint64
	report := func(force bool) {
		counts := [3]uint64{q.dropped.Load(), q.failed.Load(), q.omitted.Load()}
		if counts == reported || (!force && time.Since(lastReport) < reportInterval) {
			return
		}
		lastReport, reported = time.Now(), counts
		fields := []zap.Field{zap.Uint64("dropped_spans", counts[0]),
			zap.Uint64("spans_in_failed_exports", counts[1]), zap.Uint64("incomplete_payloads", counts[2])}
		if reason, _ := q.lastPayloadLoss.Load().(string); reason != "" {
			fields = append(fields, zap.String("last_payload_loss", reason))
		}
		if lastFailure.reason != "" {
			fields = append(fields, zap.String("last_export_failure", lastFailure.reason))
			if lastFailure.httpStatus != 0 {
				fields = append(fields, zap.Int("last_export_http_status", lastFailure.httpStatus))
			}
		}
		q.logger.Warn("Model trace data loss", fields...)
	}
	defer report(true)
	ticker := time.NewTicker(reportInterval)
	defer ticker.Stop()
	var lastSweep time.Time
	sweep := func() {
		lastSweep = time.Now()
		if reason := q.archive.sweep(); reason != "" {
			q.logger.Warn("Model trace archive maintenance failed", zap.String("reason", reason))
		}
	}
	if q.archive != nil {
		defer q.archive.root.Close()
		sweep()
	}
	var batch []sdktrace.ReadOnlySpan
	var size int
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if ctx.Err() != nil {
			q.dropped.Add(uint64(len(batch)))
		} else {
			sendCtx, cancel := context.WithTimeout(ctx, exportTimeout)
			// The synchronous OTLP request carries a status slot for this batch only.
			var status int
			err := exporter.ExportSpans(context.WithValue(sendCtx, exportAttemptKey{}, &status), batch)
			cancel()
			if err != nil {
				lastFailure = classifyExportFailure(err, status)
				q.failed.Add(uint64(len(batch)))
			}
		}
		clear(batch)
		batch, size = batch[:0], 0
		report(false)
	}
	for open := true; open; {
		var item queuedSpan
		select {
		case <-ticker.C:
			if q.archive != nil && time.Since(lastSweep) >= time.Hour {
				sweep()
			}
			report(false)
			continue
		case item, open = <-q.spans:
			if !open {
				continue
			}
		}
		if item.flushed != nil {
			flush()
			close(item.flushed)
			continue
		}
		span := q.persistArchives(ctx, item)
		// The spans have fixed metadata, events and resource. Leave room for
		// their protobuf framing and measure the only variable-sized attributes.
		spanSize := 4096
		for _, attr := range span.Attributes() {
			spanSize += len(attr.Value.AsString())
		}
		if size+spanSize > maxExportBytes {
			flush()
		}
		batch, size = append(batch, span), size+spanSize
		if len(batch) == maxBatchSpans || len(q.spans) == 0 {
			flush()
		}
	}
	flush()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), exportTimeout)
	defer cancel()
	if err := exporter.Shutdown(shutdownCtx); err != nil {
		q.logger.Warn("Model trace exporter shutdown failed")
	}
}
