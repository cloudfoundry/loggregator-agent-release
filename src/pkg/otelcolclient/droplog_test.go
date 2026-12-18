package otelcolclient

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDropLogAggregatesWithinInterval(t *testing.T) {
	var buf bytes.Buffer
	l := log.New(&buf, "", 0)
	d := newDropLog(time.Minute)
	now := time.Unix(0, 0)
	d.now = func() time.Time { return now }
	err := errors.New("down")

	for i := 0; i < 5; i++ {
		d.record(l, "metrics", "full", err)
	}
	d.record(l, "logs", "full", err) // independent key
	if got := strings.Count(buf.String(), "\n"); got != 2 {
		t.Fatalf("want 2 lines (one per key), got %d: %q", got, buf.String())
	}

	now = now.Add(2 * time.Minute)
	buf.Reset()
	d.record(l, "metrics", "full", err)
	if !strings.Contains(buf.String(), "4 more dropped") {
		t.Fatalf("want aggregated count of 4, got %q", buf.String())
	}
}

func TestDropLogFlushesTrailingCount(t *testing.T) {
	var mu sync.Mutex
	var buf bytes.Buffer
	l := log.New(lockedWriter{&mu, &buf}, "", 0)
	d := newDropLog(50 * time.Millisecond)
	d.record(l, "k", "drop", errors.New("boom"))
	d.record(l, "k", "drop", errors.New("boom"))
	d.record(l, "k", "drop", errors.New("boom"))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := buf.String()
		mu.Unlock()
		if strings.Contains(got, "(2 more dropped") {
			d.close(l)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("trailing count never logged: %q", buf.String())
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
