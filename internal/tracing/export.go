package tracing

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"git.wolfogre.com/clawogre/flashclaw/internal/diskfifo"
)

const (
	exportQueueSize = 32
	maxExportBytes  = 3 << 20
	maxQueuedRows   = 128
	exportTimeout   = 2 * time.Second
)

var errSpoolFull = errors.New("Langfuse spool is full")

type exportQueue struct {
	spans  chan sdktrace.ReadOnlySpan
	done   chan struct{}
	cancel context.CancelFunc
	logger *zap.Logger
	mu     sync.RWMutex
	closed bool
}

// spoolClient uses the SDK's span-to-OTLP transformation. Only the resulting
// protobuf envelope is persisted, with one observation per row.
type spoolClient struct{ fifo *diskfifo.Queue }

func (spoolClient) Start(context.Context) error { return nil }
func (spoolClient) Stop(context.Context) error  { return nil }
func (s spoolClient) UploadTraces(_ context.Context, spans []*tracepb.ResourceSpans) error {
	if s.fifo.Depth() >= maxQueuedRows {
		return errSpoolFull
	}
	row, err := proto.Marshal(&collector.ExportTraceServiceRequest{ResourceSpans: spans})
	if err != nil {
		return err
	}
	if len(row) > maxExportBytes {
		return errRawTraceFieldTooLarge
	}
	return s.fifo.Put(row)
}

type drainingFIFO struct {
	*diskfifo.Queue
	ingressDone <-chan struct{}
}

func (q drainingFIFO) Take(ctx context.Context) ([]byte, error) {
	return q.TakeUntil(ctx, q.ingressDone)
}

func newExportQueue(fifo *diskfifo.Queue, release func(), upload func(context.Context, []byte) error, logger *zap.Logger, archive *payloadArchive) *exportQueue {
	ctx, cancel := context.WithCancel(context.Background())
	q := &exportQueue{spans: make(chan sdktrace.ReadOnlySpan, exportQueueSize), done: make(chan struct{}), cancel: cancel, logger: logger}
	ingressDone := make(chan struct{})
	go func() {
		defer close(ingressDone)
		var maintenance <-chan time.Time
		sweep := func() {
			if reason := archive.sweep(); reason != "" {
				logger.Warn("Model trace archive maintenance failed", zap.String("reason", reason))
			}
		}
		if archive != nil {
			defer archive.root.Close()
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			maintenance = ticker.C
			sweep()
		}
		exporter := otlptrace.NewUnstarted(spoolClient{fifo})
		for {
			var span sdktrace.ReadOnlySpan
			select {
			case <-maintenance:
				sweep()
				continue
			case next, open := <-q.spans:
				if !open {
					return
				}
				span = next
			}
			if err := exporter.ExportSpans(ctx, []sdktrace.ReadOnlySpan{span}); err != nil {
				switch {
				case errors.Is(err, errRawTraceFieldTooLarge):
					logger.Error("Langfuse observation exceeds envelope size limit")
				case errors.Is(err, errSpoolFull):
					logger.Error("Langfuse observation spool is full")
				default:
					logger.Error("Langfuse observation spool enqueue failed")
				}
			}
		}
	}()
	go func() {
		defer close(q.done)
		defer release()
		defer cancel()
		runRawDelivery(ctx, drainingFIFO{fifo, ingressDone}, upload, logger)
		<-ingressDone
	}()
	return q
}

func (*exportQueue) OnStart(context.Context, sdktrace.ReadWriteSpan) {}

func (q *exportQueue) OnEnd(span sdktrace.ReadOnlySpan) {
	for _, attr := range span.Attributes() {
		if attr.Key == dropGeneration {
			return
		}
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	if !q.closed {
		select {
		case q.spans <- span:
			return
		default:
		}
	}
	q.logger.Error("Langfuse observation ingress enqueue failed")
}

func (q *exportQueue) Shutdown(ctx context.Context) error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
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

func (*exportQueue) ForceFlush(context.Context) error {
	return errors.New("Langfuse queue drains asynchronously")
}
