// Package otelcolclient contains client code for communicating with an OTel
// Collector.
package otelcolclient

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/go-loggregator/v10/rpc/loggregator_v2"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	retryInitialDelay = 1 * time.Second
	retryMaxDelay     = 30 * time.Second
)

// GRPCWriterConfig holds tunable parameters for the GRPCWriter retry behaviour.
type GRPCWriterConfig struct {
	// MaxRetries is the maximum number of retry attempts before a batch is dropped.
	MaxRetries int
	// RetryQueueSize is the per-signal capacity for pending retry batches and a
	// hard bound on the number of retained batches (at most RetryQueueSize+1
	// per signal; not a byte limit). 0 disables retry. When the queue is full the batch is dropped, so
	// MaxRetries is not guaranteed under sustained backpressure.
	RetryQueueSize int
	// OnDrop, if set, is called with the number of items (metrics, log
	// records or spans) in every batch that is dropped without being
	// delivered: retry disabled, queue full, retries exhausted or a
	// non-retryable error. It is not called for batches discarded at shutdown.
	OnDrop func(itemCount int)
}

// retryItem holds a failed export closure and a count of retry attempts already made.
type retryItem struct {
	exportFn func() error
	attempts int
	// itemCount is the number of items in the batch, reported through OnDrop.
	itemCount int
}

type GRPCWriter struct {
	// The client API for the OTel Collector metrics service
	msc colmetricspb.MetricsServiceClient

	// The client API for the OTel Collector trace service
	tsc coltracepb.TraceServiceClient

	// The client API for the OTel Collector logs service
	lsc collogspb.LogsServiceClient

	// Context passed to gRPC
	ctx context.Context

	// Cancel func invoked on shutdown
	cancel func()

	// The logger to use for errors
	l *log.Logger

	// Rate-limits retry-queue-full drop logs. Nil logs every drop.
	drops *dropLog

	// Called with the item count of each dropped batch. May be nil.
	onDrop func(itemCount int)

	// Retry configuration.
	maxRetries        int
	initialRetryDelay time.Duration
	maxRetryDelay     time.Duration

	// Per-signal queues for async retry workers. Items are enqueued by withRetry
	// and consumed by runRetryWorker goroutines started in NewGRPCWriter. The withRetry
	// method enqueues a failed batch to a per-signal buffered channel and returns
	// immediately, releasing the SignalBatcher mutex so the DiodeWriter ring
	// buffer continues to drain without stalling.
	// The channel is the only retry store. Its capacity (queue_size) bounds the
	// number of batches retained per signal at queue_size + 1, counting the one
	// the worker holds while it retries. A batch that finds the queue full is
	// dropped, so max_retries is not guaranteed when the queue is full. A
	// capacity of 0 disables retry. A nil channel disables async retry (used in
	// tests that construct GRPCWriter directly without starting workers).
	metricsRetry chan retryItem
	logsRetry    chan retryItem
	tracesRetry  chan retryItem

	// held counts items retained by retry workers outside the channels. It is
	// read only through retainedForTest and may be nil.
	held *atomic.Int64

	// Shutdown: the connection and retry workers released by Close. Nil when
	// the writer was not built by NewGRPCWriter.
	cc      *grpc.ClientConn
	workers *sync.WaitGroup
}

// retainedForTest reports the batches retained by the retry machinery for one
// lane: queued items plus items held by the worker. Test-only seam.
func (w *GRPCWriter) retainedForTest(queue chan retryItem) int {
	n := len(queue)
	if w.held != nil {
		n += int(w.held.Load())
	}
	return n
}

// NewGRPCWriter dials the provided gRPC address and returns a *GRPCWriter.
func NewGRPCWriter(addr string, tlsConfig *tls.Config, cfg GRPCWriterConfig, l *log.Logger) (*GRPCWriter, error) {
	if cfg.RetryQueueSize < 0 {
		return nil, fmt.Errorf("otel retry queue size must not be negative, got %d", cfg.RetryQueueSize)
	}
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()

	w := &GRPCWriter{
		msc:               colmetricspb.NewMetricsServiceClient(cc),
		tsc:               coltracepb.NewTraceServiceClient(cc),
		lsc:               collogspb.NewLogsServiceClient(cc),
		ctx:               ctx,
		cancel:            cancel,
		l:                 l,
		drops:             newDropLog(dropLogInterval),
		onDrop:            cfg.OnDrop,
		cc:                cc,
		workers:           &sync.WaitGroup{},
		maxRetries:        cfg.MaxRetries,
		initialRetryDelay: retryInitialDelay,
		maxRetryDelay:     retryMaxDelay,
		metricsRetry:      make(chan retryItem, cfg.RetryQueueSize),
		logsRetry:         make(chan retryItem, cfg.RetryQueueSize),
		tracesRetry:       make(chan retryItem, cfg.RetryQueueSize),
	}
	w.workers.Go(func() { w.runRetryWorker("metrics", w.metricsRetry) })
	w.workers.Go(func() { w.runRetryWorker("logs", w.logsRetry) })
	w.workers.Go(func() { w.runRetryWorker("traces", w.tracesRetry) })
	cancel = nil
	return w, nil
}

func (w GRPCWriter) WriteLogs(batch []*logspb.ResourceLogs) {
	export := func(req *collogspb.ExportLogsServiceRequest) error {
		resp, err := w.lsc.Export(w.ctx, req)
		if err != nil {
			return err
		}
		return errorOnLogsRejection(resp)
	}
	req := &collogspb.ExportLogsServiceRequest{ResourceLogs: batch}
	withRetry(w, "logs", len(batch), req, export, w.logsRetry)
}

func (w GRPCWriter) WriteMetrics(batch []*metricspb.Metric) {
	export := func(req *colmetricspb.ExportMetricsServiceRequest) error {
		resp, err := w.msc.Export(w.ctx, req)
		if err != nil {
			return err
		}
		return errorOnRejection(resp)
	}
	req := &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{
			{
				ScopeMetrics: []*metricspb.ScopeMetrics{
					{
						Metrics: batch,
					},
				},
			},
		},
	}
	withRetry(w, "metrics", len(batch), req, export, w.metricsRetry)
}

func (w GRPCWriter) WriteTrace(batch []*tracepb.ResourceSpans) {
	export := func(req *coltracepb.ExportTraceServiceRequest) error {
		resp, err := w.tsc.Export(w.ctx, req)
		if err != nil {
			return err
		}
		return errorOnTraceRejection(resp)
	}
	req := &coltracepb.ExportTraceServiceRequest{ResourceSpans: batch}
	withRetry(w, "traces", len(batch), req, export, w.tracesRetry)
}

// bytesRetry marshals req once and returns an export closure that holds only
// the marshalled bytes, not the proto objects, so a queued batch is about 6x
// smaller. Each attempt sends a fresh empty request carrying the bytes as
// unknown fields, which marshals to the identical wire bytes.
func bytesRetry[R proto.Message](req R, export func(R) error) (func() error, error) {
	raw, err := proto.Marshal(req)
	if err != nil {
		return nil, err
	}
	mt := req.ProtoReflect().Type()
	return func() error {
		r := mt.New().Interface().(R)
		r.ProtoReflect().SetUnknown(protoreflect.RawFields(raw))
		return export(r)
	}, nil
}

// isRetryable reports whether a gRPC error is transient and worth retrying.
// Only codes.Unavailable is retried — the expected code when the OTel
// Collector is down or restarting. Partial-success rejections (plain errors
// from errorOn*Rejection) return false.
func isRetryable(err error) bool {
	s, ok := status.FromError(err)
	if !ok {
		return false
	}
	return s.Code() == codes.Unavailable
}

// dropped reports itemCount lost items to the OnDrop hook, if any.
func (w GRPCWriter) dropped(itemCount int) {
	if w.onDrop != nil && itemCount > 0 {
		w.onDrop(itemCount)
	}
}

// withRetry makes a single export attempt. If the error is retryable the batch
// is handed off to the background retry worker via queue so the caller (running
// inside the SignalBatcher flush path, holding its mutex) is not blocked during
// backoff. Non-retryable errors and context errors are handled inline.
func withRetry[R proto.Message](w GRPCWriter, signal string, itemCount int, req R, export func(R) error, queue chan<- retryItem) {
	err := export(req)
	if err == nil {
		return
	}
	if w.ctx.Err() != nil {
		// Writer closed: nothing to retry or log.
		return
	}
	if !isRetryable(err) {
		w.l.Println("Write error:", err)
		w.dropped(itemCount)
		return
	}
	if cap(queue) == 0 || w.maxRetries <= 0 {
		// queue_size 0 or max_retries 0 disables retry. An unbuffered send could still pair
		// with an idle worker's receive, so drop explicitly.
		w.drops.record(w.l, signal+"/disabled", "Write error (retry disabled)", err)
		w.dropped(itemCount)
		return
	}
	if w.ctx.Err() != nil {
		return
	}
	if len(queue) == cap(queue) {
		// Full: skip the marshal, the batch would be dropped anyway.
		w.drops.record(w.l, signal+"/queue-full", "Write error (retry queue full)", err)
		w.dropped(itemCount)
		return
	}
	// Marshal lazily, only once the first attempt failed as retryable.
	exportFn, merr := bytesRetry(req, export)
	if merr != nil {
		w.l.Println("Write error (marshal for retry):", merr)
		w.dropped(itemCount)
		return
	}
	if w.ctx.Err() != nil {
		// Closed: the worker has stopped or is stopping and would not drain
		// this item. A caller racing Close past this check can still leave one
		// item in a closed writer's channel; it is released with the writer.
		return
	}
	select {
	case queue <- retryItem{exportFn: exportFn, itemCount: itemCount}:
	default:
		w.drops.record(w.l, signal+"/queue-full", "Write error (retry queue full)", err)
		w.dropped(itemCount)
	}
}

// runRetryWorker retries batches that were queued by withRetry. The channel is
// the only retry store: on each backoff tick the worker pops up to the number
// of items queued at the start of the tick, one at a time, exports each, and
// requeues the ones that still fail with a non-blocking send. The worker
// therefore holds at most one item outside the channel, so at most
// queue_size + 1 batches are retained per signal.
//
// The delay resets to initialRetryDelay when the queue is empty after a sweep
// and doubles up to maxRetryDelay otherwise. Items that exhaust maxRetries, fail
// with a non-retryable error, or find the queue full on requeue are logged and
// dropped. When the writer's context is cancelled the worker discards anything
// still queued and exits.
func (w *GRPCWriter) runRetryWorker(signal string, queue chan retryItem) {
	delay := w.initialRetryDelay
	// Each lane's worker adds and removes only its own item, so the shared
	// counter stays correct with several lanes active.
	var mine int64
	setHeld := func(n int64) {
		if w.held != nil {
			w.held.Add(n - mine)
		}
		mine = n
	}
	// stop discards whatever is still queued so that Close leaves nothing behind.
	stop := func() {
		setHeld(0)
		for {
			select {
			case <-queue:
			default:
				return
			}
		}
	}

	var first *retryItem
	for {
		if first == nil && len(queue) == 0 {
			// Block until there is work to do or the context is cancelled.
			select {
			case <-w.ctx.Done():
				stop()
				return
			case item := <-queue:
				first = &item
				setHeld(1)
				delay = w.initialRetryDelay
			}
		}

		// Wait before the retry attempt.
		select {
		case <-w.ctx.Done():
			stop()
			return
		case <-time.After(delay):
		}

		// Sweep: a snapshot of the items queued now, plus any item held over.
		n := len(queue)
		if first != nil {
			n++
		}
		succeeded, requeued, requeueDropped := 0, 0, 0
		var lastError error
		for i := 0; i < n; i++ {
			var item retryItem
			if first != nil {
				item = *first
				first = nil
			} else {
				// This worker is the only receiver, so the snapshot of n items
				// guarantees the receive does not block.
				item = <-queue
				setHeld(1)
			}
			if w.ctx.Err() != nil {
				stop()
				return
			}
			err := item.exportFn()
			if err == nil {
				succeeded++
				setHeld(0)
				continue
			}
			if w.ctx.Err() != nil {
				stop()
				return
			}
			item.attempts++
			if !isRetryable(err) || item.attempts >= w.maxRetries {
				w.drops.record(w.l, signal+"/dropped", fmt.Sprintf("Dropping %s batch after %d attempts", signal, item.attempts), err)
				w.dropped(item.itemCount)
				setHeld(0)
				continue
			}
			lastError = err
			if w.ctx.Err() != nil {
				stop()
				return
			}
			select {
			case queue <- item:
				requeued++
			default:
				requeueDropped++
				w.dropped(item.itemCount)
				w.drops.record(w.l, signal+"/requeue-full", fmt.Sprintf("Dropping %s batch after %d attempts: retry queue full", signal, item.attempts), err)
			}
			setHeld(0)
		}

		if left := len(queue); left > 0 && lastError != nil {
			w.l.Printf("Retrying %d %s batches in %s, last err: %v", left, signal, delay, lastError)
		}
		if succeeded > 0 && requeued == 0 && len(queue) == 0 {
			w.l.Printf("%s retry queue drained after recovery", signal)
		}

		// Back off while batches keep failing, including ones dropped because
		// the queue was full; new arrivals alone retry at the initial delay.
		if requeued > 0 || requeueDropped > 0 {
			delay = min(delay*2, w.maxRetryDelay)
		} else {
			delay = w.initialRetryDelay
		}
	}
}

// Close stops the retry workers, waits for them to exit, releases anything
// still queued and closes the gRPC connection.
func (w GRPCWriter) Close() error {
	w.cancel()
	if w.workers != nil {
		w.workers.Wait()
	}
	w.drops.close(w.l)
	for _, q := range []chan retryItem{w.metricsRetry, w.logsRetry, w.tracesRetry} {
		for drained := false; !drained; {
			select {
			case <-q:
			default:
				drained = true
			}
		}
	}
	if w.cc != nil {
		if err := w.cc.Close(); err != nil && status.Code(err) != codes.Canceled {
			return err
		}
	}
	return nil
}

type Client struct {
	b           *SignalBatcher
	emitTraces  bool
	emitMetrics bool
	emitLogs    bool
}

// New creates a new Client that will batch metrics and logs.
func New(w Writer, emitTraces bool, emitMetrics bool, emitLogs bool) *Client {
	return &Client{
		b:           NewSignalBatcher(100, 100*time.Millisecond, w),
		emitTraces:  emitTraces,
		emitMetrics: emitMetrics,
		emitLogs:    emitLogs,
	}
}

// Write translates an envelope to OTLP and forwards it to the connected OTel
// Collector.
func (c *Client) Write(e *loggregator_v2.Envelope) error {
	switch e.Message.(type) {
	case *loggregator_v2.Envelope_Counter:
		c.writeCounter(e)
	case *loggregator_v2.Envelope_Gauge:
		c.writeGauge(e)
	case *loggregator_v2.Envelope_Timer:
		c.writeTimer(e)
	case *loggregator_v2.Envelope_Log:
		c.writeLog(e)
	case *loggregator_v2.Envelope_Event:
		c.writeEvent(e)
	}
	return nil
}

// Close cancels the underlying context.
// TODO: add flushing of batcher before canceling
func (c *Client) Close() error {
	return c.b.w.Close()
}

// writeCounter translates a loggregator v2 Counter to OTLP and adds the metric to the pending batch.
func (c *Client) writeLog(e *loggregator_v2.Envelope) {
	if !c.emitLogs {
		return
	}
	atts := attributes(e)
	svrtyNumber := logspb.SeverityNumber_SEVERITY_NUMBER_UNSPECIFIED
	switch e.GetLog().GetType() {
	case loggregator_v2.Log_OUT:
		svrtyNumber = logspb.SeverityNumber_SEVERITY_NUMBER_INFO
	case loggregator_v2.Log_ERR:
		svrtyNumber = logspb.SeverityNumber_SEVERITY_NUMBER_ERROR
	}
	c.b.WriteLog(&logspb.ResourceLogs{
		ScopeLogs: []*logspb.ScopeLogs{
			{
				LogRecords: []*logspb.LogRecord{
					{
						TimeUnixNano:         uint64(e.GetTimestamp()), // nolint:gosec
						Attributes:           atts,
						ObservedTimeUnixNano: uint64(time.Now().UnixNano()), // nolint:gosec
						SeverityText:         svrtyNumber.String(),
						SeverityNumber:       svrtyNumber,
						Body: &commonpb.AnyValue{
							Value: &commonpb.AnyValue_StringValue{
								StringValue: string(e.GetLog().GetPayload()),
							},
						},
					},
				},
			},
		},
	})
}

func (c *Client) writeEvent(e *loggregator_v2.Envelope) {
	if !c.emitLogs {
		return
	}
	atts := attributes(e)
	body := e.GetEvent().GetBody()
	title := e.GetEvent().GetTitle()
	c.b.WriteLog(&logspb.ResourceLogs{
		ScopeLogs: []*logspb.ScopeLogs{
			{
				LogRecords: []*logspb.LogRecord{
					{
						TimeUnixNano:         uint64(e.GetTimestamp()), // nolint:gosec
						Attributes:           atts,
						ObservedTimeUnixNano: uint64(time.Now().UnixNano()), // nolint:gosec
						Body: &commonpb.AnyValue{
							Value: &commonpb.AnyValue_KvlistValue{
								KvlistValue: &commonpb.KeyValueList{
									Values: []*commonpb.KeyValue{
										{
											Key:   "title",
											Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: title}},
										},
										{
											Key:   "body",
											Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: body}},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	})
}

// writeCounter translates a loggregator v2 Counter to OTLP and adds the metric to the pending batch.
func (c *Client) writeCounter(e *loggregator_v2.Envelope) {
	if !c.emitMetrics {
		return
	}
	atts := attributes(e)
	c.b.WriteMetric(&metricspb.Metric{
		Name: e.GetCounter().GetName(),
		Data: &metricspb.Metric_Sum{
			Sum: &metricspb.Sum{
				AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
				IsMonotonic:            true,
				DataPoints: []*metricspb.NumberDataPoint{
					{
						TimeUnixNano: uint64(e.GetTimestamp()), // nolint:gosec
						Attributes:   atts,
						Value: &metricspb.NumberDataPoint_AsInt{
							AsInt: int64(e.GetCounter().GetTotal() << 1 >> 1), //#nosec G115
						},
					},
				},
			},
		},
	})
}

// writeGauge translates a loggregator v2 Gauge to OTLP and adds the metrics to the pending batch.
func (c *Client) writeGauge(e *loggregator_v2.Envelope) {
	if !c.emitMetrics {
		return
	}
	atts := attributes(e)

	for k, v := range e.GetGauge().GetMetrics() {
		c.b.WriteMetric(&metricspb.Metric{
			Name: k,
			Unit: v.GetUnit(),
			Data: &metricspb.Metric_Gauge{
				Gauge: &metricspb.Gauge{
					DataPoints: []*metricspb.NumberDataPoint{
						{
							TimeUnixNano: uint64(e.GetTimestamp()), // nolint:gosec
							Attributes:   atts,
							Value: &metricspb.NumberDataPoint_AsDouble{
								AsDouble: v.GetValue(),
							},
						},
					},
				},
			},
		})
	}
}

// writeTimer translates a loggregator v2 Timer to OTLP and adds the spans to the pending batch.
func (c *Client) writeTimer(e *loggregator_v2.Envelope) {
	if !c.emitTraces {
		return
	}

	if ok := validateTimerTags(e.GetTags()); !ok {
		return
	}

	spanId, err := hex.DecodeString(e.GetTags()["span_id"])
	if err != nil {
		return
	}
	traceId, err := hex.DecodeString(e.GetTags()["trace_id"])
	if err != nil {
		return
	}

	name := e.GetTimer().GetName()
	if uri, ok := e.GetTags()["uri"]; ok {
		if u, err := url.Parse(uri); err == nil {
			name = u.Path
		}
	}

	kind := tracepb.Span_SPAN_KIND_INTERNAL
	if e.GetTags()["peer_type"] == "Server" {
		kind = tracepb.Span_SPAN_KIND_SERVER
	}

	atts := attributes(e)
	c.b.WriteTrace(&tracepb.ResourceSpans{
		ScopeSpans: []*tracepb.ScopeSpans{
			{
				Spans: []*tracepb.Span{
					{
						TraceId:           traceId,
						SpanId:            spanId,
						Name:              name,
						Kind:              kind,
						StartTimeUnixNano: uint64(e.GetTimer().GetStart()), // nolint:gosec
						EndTimeUnixNano:   uint64(e.GetTimer().GetStop()),  // nolint:gosec
						Status: &tracepb.Status{
							Code: tracepb.Status_STATUS_CODE_UNSET,
						},
						Attributes: atts,
					},
				},
			},
		},
	})
}

func errorOnRejection(r *colmetricspb.ExportMetricsServiceResponse) error {
	if ps := r.GetPartialSuccess(); ps != nil && ps.GetRejectedDataPoints() > 0 {
		return errors.New(ps.GetErrorMessage())
	}
	return nil
}

func errorOnTraceRejection(r *coltracepb.ExportTraceServiceResponse) error {
	if ps := r.GetPartialSuccess(); ps != nil && ps.GetRejectedSpans() > 0 {
		return errors.New(ps.GetErrorMessage())
	}
	return nil
}

func errorOnLogsRejection(r *collogspb.ExportLogsServiceResponse) error {
	if ps := r.GetPartialSuccess(); ps != nil && ps.GetRejectedLogRecords() > 0 {
		return errors.New(ps.GetErrorMessage())
	}
	return nil
}

// attributes converts envelope tags to OTel key/value attributes.
func attributes(e *loggregator_v2.Envelope) []*commonpb.KeyValue {
	atts := []*commonpb.KeyValue{
		{
			Key:   "instance_id",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: e.GetInstanceId()}},
		},
		{
			Key:   "source_id",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: e.GetSourceId()}},
		},
	}

	for k, v := range e.Tags {
		if k == "instance_id" || k == "source_id" || k == "__v1_type" || k == "span_id" || k == "trace_id" {
			continue
		}

		atts = append(atts, &commonpb.KeyValue{
			Key:   k,
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}},
		})
	}
	return atts
}

func validateTimerTags(tags map[string]string) bool {
	if tags == nil {
		return false
	}
	if tags["peer_type"] == "Client" {
		return false
	}
	if tags["span_id"] == "" {
		return false
	}
	if tags["trace_id"] == "" {
		return false
	}
	return true
}
