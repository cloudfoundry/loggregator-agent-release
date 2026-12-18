package otelcolclient

// Tests for bounded async OTLP retry memory: forwarder-agent memory growth
// while the OTel collector refuses data with gRPC Unavailable (e.g.
// memory_limiter engaged).
//
// A fake collector refuses every export with codes.Unavailable. The retained
// batch count (channel length plus items held by the retry worker, via the
// retainedForTest seam) must never exceed queue_size + 1 per lane. Heap checks
// at production-default scale need REPRO_LARGE=1.

import (
	"context"
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/go-loggregator/v10/rpc/loggregator_v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errRefused = status.Error(codes.Unavailable, "data refused due to high memory usage")

type unavailableMetricsClient struct {
	exports     atomic.Int64
	exportDelay time.Duration
}

func (c *unavailableMetricsClient) Export(_ context.Context, _ *colmetricspb.ExportMetricsServiceRequest, _ ...grpc.CallOption) (*colmetricspb.ExportMetricsServiceResponse, error) {
	c.exports.Add(1)
	if c.exportDelay > 0 {
		time.Sleep(c.exportDelay)
	}
	return nil, errRefused
}

type unavailableLogsClient struct {
	exportDelay time.Duration
}

func (c *unavailableLogsClient) Export(_ context.Context, _ *collogspb.ExportLogsServiceRequest, _ ...grpc.CallOption) (*collogspb.ExportLogsServiceResponse, error) {
	if c.exportDelay > 0 {
		time.Sleep(c.exportDelay)
	}
	return nil, errRefused
}

type unavailableTraceClient struct {
	exportDelay time.Duration
}

func (c *unavailableTraceClient) Export(_ context.Context, _ *coltracepb.ExportTraceServiceRequest, _ ...grpc.CallOption) (*coltracepb.ExportTraceServiceResponse, error) {
	if c.exportDelay > 0 {
		time.Sleep(c.exportDelay)
	}
	return nil, errRefused
}

// newRetryWriter builds a GRPCWriter with all three retry workers running and
// the retainedForTest counter wired up. Callers stop it with w.Close().
func newRetryWriter(queueSize, maxRetries int, initial, maxDelay time.Duration, l *log.Logger, msc colmetricspb.MetricsServiceClient, lsc collogspb.LogsServiceClient, tsc coltracepb.TraceServiceClient) *GRPCWriter {
	ctx, cancel := context.WithCancel(context.Background())
	w := &GRPCWriter{
		msc: msc, lsc: lsc, tsc: tsc,
		ctx:               ctx,
		cancel:            cancel,
		l:                 l,
		maxRetries:        maxRetries,
		initialRetryDelay: initial,
		maxRetryDelay:     maxDelay,
		held:              &atomic.Int64{},
		metricsRetry:      make(chan retryItem, queueSize),
		logsRetry:         make(chan retryItem, queueSize),
		tracesRetry:       make(chan retryItem, queueSize),
	}
	go w.runRetryWorker("metrics", w.metricsRetry)
	go w.runRetryWorker("logs", w.logsRetry)
	go w.runRetryWorker("traces", w.tracesRetry)
	return w
}

func gorouterStyleEnvelope(i int) *loggregator_v2.Envelope {
	return &loggregator_v2.Envelope{
		SourceId:   "gorouter",
		InstanceId: "0",
		Timestamp:  time.Now().UnixNano(),
		Tags: map[string]string{
			"deployment":     "cf-0123456789abcdef0123",
			"job":            "router",
			"index":          "a1b2c3d4-aaaa-bbbb-cccc-0123456789ab",
			"ip":             "10.0.16.12",
			"origin":         "gorouter",
			"organization":   "org-" + strconv.Itoa(i%50),
			"space":          "space-" + strconv.Itoa(i%200),
			"app_name":       "my-application-" + strconv.Itoa(i%1000),
			"app_id":         fmt.Sprintf("00000000-0000-0000-0000-%012d", i%1000),
			"status_code":    "200",
			"request_method": "GET",
			"route":          "my-application-" + strconv.Itoa(i%1000) + ".apps.example.com",
		},
		Message: &loggregator_v2.Envelope_Counter{
			Counter: &loggregator_v2.Counter{Name: "http_requests", Total: uint64(i)}, //nolint:gosec
		},
	}
}

// heapAllocAfterGC returns live heap bytes after a forced collection.
func heapAllocAfterGC() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func appLogEnvelope(i int) *loggregator_v2.Envelope {
	return &loggregator_v2.Envelope{
		SourceId:   "00000000-0000-0000-0000-" + fmt.Sprintf("%012d", i%1000),
		InstanceId: "0",
		Timestamp:  time.Now().UnixNano(),
		Tags: map[string]string{
			"deployment":   "cf-0123456789abcdef0123",
			"job":          "diego-cell",
			"index":        "a1b2c3d4-aaaa-bbbb-cccc-0123456789ab",
			"ip":           "10.0.16.20",
			"origin":       "rep",
			"organization": "org-" + strconv.Itoa(i%50),
			"space":        "space-" + strconv.Itoa(i%200),
			"app_name":     "my-application-" + strconv.Itoa(i%1000),
			"process_type": "web",
			"source_type":  "APP/PROC/WEB",
			"instance_id":  "0",
			"process_id":   "a1b2c3d4-aaaa-bbbb-cccc-0123456789ab",
		},
		Message: &loggregator_v2.Envelope_Log{
			Log: &loggregator_v2.Log{
				Payload: []byte(fmt.Sprintf("2026-12-09T10:00:00.000Z INFO request handled path=/api/v1/items/%d status=200 duration_ms=12 user=anonymous", i)),
				Type:    loggregator_v2.Log_OUT,
			},
		},
	}
}

// ---- AC1: bounded retained batches, all signals ---------------------------------

type laneUnderTest struct {
	name     string
	write    func(w *GRPCWriter, i int)
	retained func(w *GRPCWriter) int
}

var lanesUnderTest = []laneUnderTest{
	{"metrics",
		func(w *GRPCWriter, i int) {
			w.WriteMetrics([]*metricspb.Metric{{Name: "m" + strconv.Itoa(i)}})
		},
		func(w *GRPCWriter) int { return w.retainedForTest(w.metricsRetry) }},
	{"logs",
		func(w *GRPCWriter, i int) {
			w.WriteLogs([]*logspb.ResourceLogs{{SchemaUrl: "l" + strconv.Itoa(i)}})
		},
		func(w *GRPCWriter) int { return w.retainedForTest(w.logsRetry) }},
	{"traces",
		func(w *GRPCWriter, i int) {
			w.WriteTrace([]*tracepb.ResourceSpans{{SchemaUrl: "t" + strconv.Itoa(i)}})
		},
		func(w *GRPCWriter) int { return w.retainedForTest(w.tracesRetry) }},
}

var _ = Describe("bounded retry memory", func() {
	DescribeTable("bounded retained batches (metrics, logs, traces; refusing and slow)",
		func(lane laneUnderTest, exportDelay time.Duration) {
			const queueSize = 32
			w := newRetryWriter(queueSize, 7, 2*time.Millisecond, 5*time.Millisecond,
				log.New(GinkgoWriter, "", 0),
				&unavailableMetricsClient{exportDelay: exportDelay},
				&unavailableLogsClient{exportDelay: exportDelay},
				&unavailableTraceClient{exportDelay: exportDelay})
			defer w.Close() //nolint:errcheck

			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					lane.write(w, i)
				}
			}()

			peak := 0
			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if n := lane.retained(w); n > peak {
					peak = n
				}
				time.Sleep(time.Millisecond)
			}
			close(stop)
			<-done
			fmt.Fprintf(GinkgoWriter, "AC1: %s delay=%s peak retained=%d (limit %d)\n", lane.name, exportDelay, peak, queueSize+1)
			Expect(peak).To(BeNumerically(">", 0))
			Expect(peak).To(BeNumerically("<=", queueSize+1))
		},
		func(lane laneUnderTest, d time.Duration) string { return lane.name + " delay " + d.String() },
		Entry(nil, lanesUnderTest[0], time.Duration(0)),
		Entry(nil, lanesUnderTest[0], 2*time.Millisecond),
		Entry(nil, lanesUnderTest[1], time.Duration(0)),
		Entry(nil, lanesUnderTest[1], 2*time.Millisecond),
		Entry(nil, lanesUnderTest[2], time.Duration(0)),
		Entry(nil, lanesUnderTest[2], 2*time.Millisecond),
	)
})

// ---- AC2: heap bound at production-default scale (REPRO_LARGE=1) -------------

type heapLogSink struct{ lines atomic.Int64 }

func (s *heapLogSink) Write(p []byte) (int, error) { s.lines.Add(1); return len(p), nil }

func runHeapRepro(withLogs bool, duration time.Duration) uint64 {
	sink := &heapLogSink{}
	w := newRetryWriter(1024, 7, 50*time.Millisecond, 50*time.Millisecond, log.New(sink, "", 0),
		&unavailableMetricsClient{exportDelay: 300 * time.Microsecond},
		&unavailableLogsClient{exportDelay: 300 * time.Microsecond},
		&unavailableTraceClient{})
	defer w.Close() //nolint:errcheck

	c := New(w, false, true, withLogs)
	c.b = NewSignalBatcher(100, 100*time.Millisecond, w)

	base := heapAllocAfterGC()
	deadline := time.Now().Add(duration)
	for i := 0; time.Now().Before(deadline); i++ {
		_ = c.Write(gorouterStyleEnvelope(i))
		if withLogs {
			_ = c.Write(appLogEnvelope(i))
		}
	}
	time.Sleep(100 * time.Millisecond) // let the retry workers finish a sweep
	heap := heapAllocAfterGC()
	if heap < base {
		return 0
	}
	return heap - base
}

var _ = Describe("default-scale heap bound", Label("repro-large"), func() {
	DescribeTable("default-scale heap bound",
		func(withLogs bool, limitMiB float64) {
			if os.Getenv("REPRO_LARGE") == "" {
				Skip("set REPRO_LARGE=1 to run at production-default scale")
			}
			heap := float64(runHeapRepro(withLogs, 20*time.Second)) / (1 << 20)
			fmt.Fprintf(GinkgoWriter, "AC2: withLogs=%v heap growth=%.1f MiB (limit %.0f)\n", withLogs, heap, limitMiB)
			Expect(heap).To(BeNumerically("<", limitMiB))
		},
		Entry("metrics only", false, 190.0),
		Entry("metrics and logs", true, 300.0),
	)
})

// ---- O2: overflow log volume during an outage ---------------------------------

type lineRate struct {
	mu    sync.Mutex
	lines map[string]int
}

func (r *lineRate) Write(p []byte) (int, error) {
	s := string(p)
	key := "other"
	switch {
	case strings.Contains(s, "retry queue full"):
		key = "retry queue full"
	case strings.Contains(s, "Dropping"):
		key = "Dropping"
	case strings.Contains(s, "Retrying"):
		key = "Retrying"
	}
	r.mu.Lock()
	r.lines[key]++
	r.mu.Unlock()
	return len(p), nil
}

var _ = Describe("overflow log volume", Label("repro-o2"), func() {
	It("measures log lines per second with a full queue under a refusing collector", func() {
		if os.Getenv("REPRO_LARGE") != "1" {
			Skip("set REPRO_LARGE=1 to measure overflow log volume")
		}
		sink := &lineRate{lines: map[string]int{}}
		w := newRetryWriter(1024, 7, 50*time.Millisecond, 50*time.Millisecond, log.New(sink, "", 0),
			&unavailableMetricsClient{}, &unavailableLogsClient{}, &unavailableTraceClient{})
		defer w.Close() //nolint:errcheck
		c := New(w, false, true, false)
		c.b = NewSignalBatcher(100, 100*time.Millisecond, w)

		// Producer paced at ~100k envelopes/s (1000 batches/s) to reach overflow quickly.
		start := time.Now()
		for i := 0; time.Since(start) < 10*time.Second; i++ {
			_ = c.Write(gorouterStyleEnvelope(i))
			if i%100 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
		sink.mu.Lock()
		defer sink.mu.Unlock()
		fmt.Fprintf(GinkgoWriter, "O2: 10s, lines by kind: %v, goroutines=%d\n", sink.lines, runtime.NumGoroutine())
	})
})
