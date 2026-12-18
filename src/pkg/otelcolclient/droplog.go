package otelcolclient

import (
	"log"
	"sync"
	"time"
)

// dropLogInterval is the minimum gap between "retry queue full" log lines for
// one signal and drop site. During a sustained collector outage the queue overflows on every
// flush, so unthrottled logging would emit one line per batch.
const dropLogInterval = 10 * time.Second

// dropLog rate-limits and aggregates overflow log lines per key. The first
// event for a key is logged immediately; events inside the interval are
// counted and reported, with the count, on the next line after it elapses.
// A nil *dropLog logs every event.
type dropLog struct {
	mu       sync.Mutex
	interval time.Duration
	now      func() time.Time
	keys     map[string]*dropState
	closed   bool
}

type dropState struct {
	last       time.Time
	suppressed int
	timer      *time.Timer
	msg        string
	err        error
}

func newDropLog(interval time.Duration) *dropLog {
	return &dropLog{interval: interval, now: time.Now, keys: map[string]*dropState{}}
}

// record logs msg for key unless one was logged within the interval, in which
// case it is counted for the next line.
func (d *dropLog) record(l *log.Logger, key, msg string, err error) {
	if d == nil {
		l.Printf("%s: %v", msg, err)
		return
	}
	d.mu.Lock()
	st, ok := d.keys[key]
	if !ok {
		st = &dropState{}
		d.keys[key] = st
	}
	now := d.now()
	if ok && !d.closed && now.Sub(st.last) < d.interval {
		st.suppressed++
		st.msg, st.err = msg, err
		if st.timer == nil {
			// Report the count even if no further drop arrives.
			st.timer = time.AfterFunc(d.interval-now.Sub(st.last), func() { d.flush(l, key) })
		}
		d.mu.Unlock()
		return
	}
	n := st.takePending()
	st.last = now
	d.mu.Unlock()
	if n > 0 {
		l.Printf("%s: %v (%d more dropped since the last log)", msg, err, n)
		return
	}
	l.Printf("%s: %v", msg, err)
}

// takePending clears and returns the suppressed count. Callers hold d.mu.
func (st *dropState) takePending() int {
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	n := st.suppressed
	st.suppressed = 0
	return n
}

// flush logs the suppressed count for key, if any.
func (d *dropLog) flush(l *log.Logger, key string) {
	d.mu.Lock()
	st := d.keys[key]
	n := st.takePending()
	msg, err := st.msg, st.err
	st.last = d.now()
	d.mu.Unlock()
	if n > 0 {
		l.Printf("%s: %v (%d more dropped since the last log)", msg, err, n)
	}
}

// close flushes every pending count and stops further timers. Safe on nil.
func (d *dropLog) close(l *log.Logger) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.closed = true
	keys := make([]string, 0, len(d.keys))
	for k := range d.keys {
		keys = append(keys, k)
	}
	d.mu.Unlock()
	for _, k := range keys {
		d.flush(l, k)
	}
}
