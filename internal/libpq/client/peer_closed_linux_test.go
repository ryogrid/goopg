package client

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A connection that the server has closed is seen as closed at once, also if the
// reader goroutine is just reading the server's last message.
func TestPeerClosedWhileReading(t *testing.T) {
	var closes, late atomic.Int64
	var wg sync.WaitGroup
	end := time.Now().Add(3 * time.Second)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Error(err)
				return
			}
			defer l.Close()
			for time.Now().Before(end) {
				c, err := net.Dial("tcp", l.Addr().String())
				if err != nil {
					t.Error(err)
					return
				}
				s, err := l.Accept()
				if err != nil {
					t.Error(err)
					return
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					buf := make([]byte, 8192)
					for {
						if _, err := c.Read(buf); err != nil {
							return
						}
					}
				}()
				time.Sleep(100 * time.Microsecond)
				if peerClosed(c) {
					t.Error("an open connection is reported as closed")
				}
				_, _ = s.Write(make([]byte, 130))
				_ = s.Close()
				closes.Add(1)
				if !peerClosed(c) {
					late.Add(1)
				}
				<-done
				_ = c.Close()
			}
		}()
	}
	wg.Wait()
	if late.Load() > 0 {
		t.Errorf("%d of %d closed connections were reported as open", late.Load(), closes.Load())
	}
}
