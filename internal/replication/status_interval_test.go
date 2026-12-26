package replication

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

func TestStatusInterval(t *testing.T) {
	val, known := "3", true
	iv := statusIntervalOf(func(string) (string, bool) { return val, known })
	if got := iv(); got != 3*time.Second {
		t.Errorf("3: %v", got)
	}
	c := newStatusClock(iv, 0)
	defer c.ticker.Stop()
	if c.due() {
		t.Error("due at once")
	}
	c.last = time.Now().Add(-3 * time.Second)
	if !c.due() || c.due() {
		t.Error("not due once after its interval")
	}
	// Without an interval only a request of the other side is answered.
	c.last, val = time.Now().Add(-time.Hour), "0"
	r := &LogicalReceiver{cfg: LogicalReceiverConfig{StatusIntervalFunc: iv}}
	if c.due() || r.reports() {
		t.Error("0 still reports")
	}
	val = "1"
	if !c.due() || !r.reports() {
		t.Error("a new value is not used")
	}
	if known = false; iv() != 10*time.Second {
		t.Errorf("default: %v", iv())
	}
}

// The loop of an apply worker without traffic reports each interval, and takes
// the value of a reload.
func TestLogicalReceiverStatusInterval(t *testing.T) {
	var secs, bytes atomic.Int64
	secs.Store(3600)
	here, there := net.Pipe()
	defer there.Close()
	go func() { // the publisher reads the reports
		buf := make([]byte, 256)
		for {
			n, err := there.Read(buf)
			bytes.Add(int64(n))
			if err != nil && err != io.EOF {
				return
			}
		}
	}()
	r := NewLogicalReceiver(LogicalReceiverConfig{StatusIntervalFunc: func() time.Duration { return time.Duration(secs.Load()) * time.Second }})
	r.conn, r.r, r.w = here, libpq.NewFrameReader(here), libpq.NewFrameWriter(here)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.streamLoop(ctx) }()
	time.Sleep(2500 * time.Millisecond)
	if n := bytes.Load(); n != 0 {
		t.Errorf("reported %d bytes with an interval of an hour", n)
	}
	secs.Store(1)
	if !waitFor(t, 20*time.Second, func() bool { return bytes.Load() > 0 }) {
		t.Error("no report with an interval of 1 s")
	}
	cancel()
	<-done
	here.Close()
}
