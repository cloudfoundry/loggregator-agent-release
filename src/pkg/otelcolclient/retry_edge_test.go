package otelcolclient

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type scriptedMetricsClient struct {
	calls   atomic.Int64
	results []error
}

func (c *scriptedMetricsClient) Export(_ context.Context, _ *colmetricspb.ExportMetricsServiceRequest, _ ...grpc.CallOption) (*colmetricspb.ExportMetricsServiceResponse, error) {
	i := int(c.calls.Add(1)) - 1
	if i < len(c.results) && c.results[i] != nil {
		return nil, c.results[i]
	}
	return &colmetricspb.ExportMetricsServiceResponse{}, nil
}

var _ = Describe("retry edge cases", func() {
	var logger = log.New(io.Discard, "", 0)

	It("keeps the retry worker alive after a Canceled status from a proxy", func() {
		c := &scriptedMetricsClient{results: []error{
			errRefused,                            // A: first attempt, queued
			status.Error(codes.Canceled, "proxy"), // A: retry, dropped
			errRefused,                            // B: first attempt, queued
			nil,                                   // B: retry succeeds
		}}
		w := newRetryWriter(4, 3, 5*time.Millisecond, 20*time.Millisecond, logger, c, nil, nil)
		DeferCleanup(w.Close)

		w.WriteMetrics([]*metricspb.Metric{{Name: "a"}})
		Eventually(c.calls.Load, 2*time.Second).Should(BeEquivalentTo(2))
		w.WriteMetrics([]*metricspb.Metric{{Name: "b"}})
		Eventually(c.calls.Load, 2*time.Second).Should(BeEquivalentTo(4))
	})

	It("does not retry when max_retries is 0", func() {
		c := &scriptedMetricsClient{results: []error{errRefused, errRefused, errRefused}}
		w := newRetryWriter(4, 0, 5*time.Millisecond, 20*time.Millisecond, logger, c, nil, nil)
		DeferCleanup(w.Close)

		w.WriteMetrics([]*metricspb.Metric{{Name: "a"}})
		Consistently(c.calls.Load, 200*time.Millisecond).Should(BeEquivalentTo(1))
	})

	It("rejects a negative retry queue size", func() {
		_, err := NewGRPCWriter("localhost:0", &tls.Config{MinVersion: tls.VersionTLS12}, GRPCWriterConfig{MaxRetries: 1, RetryQueueSize: -1}, logger)
		Expect(err).To(MatchError(ContainSubstring("must not be negative")))
	})

	It("Close waits for retry workers and is safe to call twice", func() {
		w, err := NewGRPCWriter("localhost:0", &tls.Config{MinVersion: tls.VersionTLS12}, GRPCWriterConfig{MaxRetries: 1, RetryQueueSize: 2}, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.Close()).To(Succeed())
		Expect(w.Close()).To(Succeed())
	})

	Describe("dropped batch accounting", func() {
		var dropped atomic.Int64
		BeforeEach(func() { dropped.Store(0) })

		batch := func(n int) []*metricspb.Metric {
			b := make([]*metricspb.Metric, n)
			for i := range b {
				b[i] = &metricspb.Metric{Name: "m"}
			}
			return b
		}

		It("counts the items of a batch dropped because retry is disabled", func() {
			c := &scriptedMetricsClient{results: []error{errRefused}}
			w := newRetryWriter(4, 0, 5*time.Millisecond, 20*time.Millisecond, logger, c, nil, nil)
			w.onDrop = func(n int) { dropped.Add(int64(n)) }
			DeferCleanup(w.Close)

			w.WriteMetrics(batch(3))
			Expect(dropped.Load()).To(BeEquivalentTo(3))
		})

		It("counts the items of a batch dropped after retries are exhausted", func() {
			c := &scriptedMetricsClient{results: []error{errRefused, errRefused, errRefused}}
			w := newRetryWriter(4, 2, 5*time.Millisecond, 20*time.Millisecond, logger, c, nil, nil)
			w.onDrop = func(n int) { dropped.Add(int64(n)) }
			DeferCleanup(w.Close)

			w.WriteMetrics(batch(5))
			Eventually(dropped.Load, 2*time.Second).Should(BeEquivalentTo(5))
		})

		It("counts a batch dropped on a non-retryable error", func() {
			c := &scriptedMetricsClient{results: []error{status.Error(codes.InvalidArgument, "bad")}}
			w := newRetryWriter(4, 2, 5*time.Millisecond, 20*time.Millisecond, logger, c, nil, nil)
			w.onDrop = func(n int) { dropped.Add(int64(n)) }
			DeferCleanup(w.Close)

			w.WriteMetrics(batch(2))
			Expect(dropped.Load()).To(BeEquivalentTo(2))
		})

		It("does not count a batch that is delivered after a retry", func() {
			c := &scriptedMetricsClient{results: []error{errRefused}}
			w := newRetryWriter(4, 3, 5*time.Millisecond, 20*time.Millisecond, logger, c, nil, nil)
			w.onDrop = func(n int) { dropped.Add(int64(n)) }
			DeferCleanup(w.Close)

			w.WriteMetrics(batch(4))
			Eventually(c.calls.Load, 2*time.Second).Should(BeEquivalentTo(2))
			Consistently(dropped.Load, 100*time.Millisecond).Should(BeZero())
		})
	})
})
