package otelcolclient

import (
	"bytes"
	"context"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// recoveringMetricsClient refuses with Unavailable until recover() is called,
// recording the wire bytes of the first request it accepts and the time of
// every attempt.
type recoveringMetricsClient struct {
	mu        sync.Mutex
	recovered bool
	attempts  []time.Time
	accepted  []byte
	done      chan struct{}
}

func newRecoveringMetricsClient() *recoveringMetricsClient {
	return &recoveringMetricsClient{done: make(chan struct{})}
}

func (c *recoveringMetricsClient) recoverNow() {
	c.mu.Lock()
	c.recovered = true
	c.mu.Unlock()
}

func (c *recoveringMetricsClient) Export(_ context.Context, in *colmetricspb.ExportMetricsServiceRequest, _ ...grpc.CallOption) (*colmetricspb.ExportMetricsServiceResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts = append(c.attempts, time.Now())
	if !c.recovered {
		return nil, errRefused
	}
	if c.accepted == nil {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(in)
		if err != nil {
			return nil, err
		}
		c.accepted = b
		close(c.done)
	}
	return &colmetricspb.ExportMetricsServiceResponse{}, nil
}

func (c *recoveringMetricsClient) attemptTimes() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.attempts...)
}

var _ = Describe("retry semantics", func() {
	It("retry honors max_retries and backoff", func() {
		msc := &unavailableMetricsClient{}
		var times sync.Mutex
		var stamps []time.Time
		counting := &timedMetricsClient{inner: msc, mu: &times, stamps: &stamps}
		w := newRetryWriter(16, 3, 100*time.Millisecond, 400*time.Millisecond,
			log.New(GinkgoWriter, "", 0), counting, nil, nil)
		defer w.Close() //nolint:errcheck

		w.WriteMetrics([]*metricspb.Metric{{Name: "m"}})

		// One inline attempt plus max_retries retries, then dropped for good.
		Eventually(func() int64 { return msc.exports.Load() }, 10*time.Second).Should(BeNumerically(">=", 4))
		Eventually(func() int { return w.retainedForTest(w.metricsRetry) }, 10*time.Second).Should(BeZero())
		Consistently(func() int64 { return msc.exports.Load() }, 300*time.Millisecond).Should(Equal(int64(4)))

		// Backoff: the delay between attempts does not shrink and starts at the initial delay.
		times.Lock()
		defer times.Unlock()
		Expect(len(stamps)).To(BeNumerically(">=", 4))
		first := stamps[2].Sub(stamps[1])
		Expect(first).To(BeNumerically(">=", 80*time.Millisecond))
		// Doubling: the second gap is clearly longer than the first.
		Expect(stamps[3].Sub(stamps[2])).To(BeNumerically(">=", first*5/4))
	})

	It("delivers identical content after recovery", func() {
		msc := newRecoveringMetricsClient()
		w := newRetryWriter(16, 1000, 5*time.Millisecond, 10*time.Millisecond,
			log.New(GinkgoWriter, "", 0), msc, nil, nil)
		defer w.Close() //nolint:errcheck

		batch := func() []*metricspb.Metric {
			return []*metricspb.Metric{{
				Name: "http_requests", Unit: "1",
				Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
					IsMonotonic: true,
					DataPoints:  []*metricspb.NumberDataPoint{{TimeUnixNano: 42, Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: 7}}},
				}},
			}}
		}
		expected, err := proto.MarshalOptions{Deterministic: true}.Marshal(&colmetricspb.ExportMetricsServiceRequest{
			ResourceMetrics: []*metricspb.ResourceMetrics{{ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: batch()}}}},
		})
		Expect(err).NotTo(HaveOccurred())

		w.WriteMetrics(batch())
		Eventually(func() int { return len(msc.attemptTimes()) }).Should(BeNumerically(">=", 2))
		msc.recoverNow()
		Eventually(msc.done, 2*time.Second).Should(BeClosed())

		msc.mu.Lock()
		defer msc.mu.Unlock()
		Expect(bytes.Equal(msc.accepted, expected)).To(BeTrue(), "retried payload differs from the original request on the wire")
	})

	It("retry item retains only marshalled bytes", func() {
		msc := &unavailableMetricsClient{}
		w := newRetryWriter(16, 100000, 20*time.Millisecond, 20*time.Millisecond,
			log.New(GinkgoWriter, "", 0), msc, nil, nil)
		defer w.Close() //nolint:errcheck

		var finalized atomic.Bool
		func() {
			m := &metricspb.Metric{Name: "finalized-probe"}
			runtime.SetFinalizer(m, func(*metricspb.Metric) { finalized.Store(true) })
			w.WriteMetrics([]*metricspb.Metric{m})
		}()

		// The batch has failed once and is awaiting retry; the proto graph must be collectable.
		Eventually(func() int { return w.retainedForTest(w.metricsRetry) }).Should(BeNumerically(">=", 1))
		Eventually(func() bool {
			runtime.GC()
			return finalized.Load()
		}, 3*time.Second, 20*time.Millisecond).Should(BeTrue(), "retained retry item still references the proto batch")
		Expect(w.retainedForTest(w.metricsRetry)).To(BeNumerically(">=", 1), "item must still be pending retry")
	})

	It("queue_size 0 drops without retry", func() {
		before := runtime.NumGoroutine()
		msc := &unavailableMetricsClient{}
		w := newRetryWriter(0, 3, time.Millisecond, 5*time.Millisecond,
			log.New(GinkgoWriter, "", 0), msc, nil, nil)

		for i := 0; i < 20; i++ {
			w.WriteMetrics([]*metricspb.Metric{{Name: "m"}})
		}
		Consistently(func() int { return w.retainedForTest(w.metricsRetry) }, 200*time.Millisecond).Should(BeZero())
		Expect(msc.exports.Load()).To(Equal(int64(20)), "each batch is exported once and never retried")

		Expect(w.Close()).To(Succeed())
		Eventually(runtime.NumGoroutine, 2*time.Second).Should(BeNumerically("<=", before))
	})

	It("close mid-sweep retains nothing", func() {
		before := runtime.NumGoroutine()
		msc := &unavailableMetricsClient{exportDelay: 5 * time.Millisecond}
		w := newRetryWriter(64, 1000, 2*time.Millisecond, 5*time.Millisecond,
			log.New(GinkgoWriter, "", 0), msc, nil, nil)

		for i := 0; i < 64; i++ {
			w.WriteMetrics([]*metricspb.Metric{{Name: "m"}})
		}
		// Wait for the worker to be sweeping, then queue more behind it.
		Eventually(func() int64 { return msc.exports.Load() }).Should(BeNumerically(">=", 67))
		for i := 0; i < 10; i++ {
			w.WriteMetrics([]*metricspb.Metric{{Name: "late"}})
		}

		Expect(w.Close()).To(Succeed())
		Eventually(func() int { return w.retainedForTest(w.metricsRetry) }, 2*time.Second).Should(BeZero())
		Eventually(runtime.NumGoroutine, 2*time.Second).Should(BeNumerically("<=", before))
	})
})

// timedMetricsClient records the time of each Export call and delegates.
type timedMetricsClient struct {
	inner  *unavailableMetricsClient
	mu     *sync.Mutex
	stamps *[]time.Time
}

func (c *timedMetricsClient) Export(ctx context.Context, in *colmetricspb.ExportMetricsServiceRequest, o ...grpc.CallOption) (*colmetricspb.ExportMetricsServiceResponse, error) {
	c.mu.Lock()
	*c.stamps = append(*c.stamps, time.Now())
	c.mu.Unlock()
	return c.inner.Export(ctx, in, o...)
}
