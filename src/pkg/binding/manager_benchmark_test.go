package binding_test

import (
	"fmt"
	"io"
	"log"
	"testing"
	"time"

	metricsHelpers "code.cloudfoundry.org/go-metric-registry/testhelpers"
	"code.cloudfoundry.org/loggregator-agent-release/src/pkg/binding"
	"code.cloudfoundry.org/loggregator-agent-release/src/pkg/egress/syslog"
)

// newBenchManager returns a manager with one bound app ("app-1") whose drain
// writer is already created, so benchmarks measure only steady-state GetDrains.
func newBenchManager(b *testing.B) *binding.Manager {
	b.Helper()

	apps := newStubBindingFetcher()
	apps.bindings <- []syslog.Binding{
		{AppId: "app-1", Hostname: "host-1", Drain: syslog.Drain{Url: "syslog://drain.url.com"}},
	}
	aggs := newStubBindingFetcher()
	aggs.bindings <- nil
	m := binding.NewManager(
		apps,
		aggs,
		newSpyConnector(),
		metricsHelpers.NewMetricsRegistry(),
		10*time.Minute,
		10*time.Minute,
		10*time.Minute,
		log.New(io.Discard, "", 0),
	)
	go m.Run()

	deadline := time.Now().Add(5 * time.Second)
	for len(m.GetDrains("app-1")) == 0 {
		if time.Now().After(deadline) {
			b.Fatal("binding was not loaded")
		}
		time.Sleep(time.Millisecond)
	}
	return m
}

func BenchmarkGetDrainsBound(b *testing.B) {
	m := newBenchManager(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.GetDrains("app-1")
	}
}

func BenchmarkGetDrainsUniqueUnbound(b *testing.B) {
	m := newBenchManager(b)
	ids := make([]string, 1<<16)
	for i := range ids {
		ids[i] = fmt.Sprintf("unbound-%d", i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.GetDrains(ids[i&(len(ids)-1)])
	}
}
