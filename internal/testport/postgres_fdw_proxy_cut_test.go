package testport

import (
	"io"
	"net"
	"testing"
	"time"
)

// TestPGProxyCut: cutting the connections while the clients send does not hang.
func TestPGProxyCut(t *testing.T) {
	server, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		for {
			c, err := server.Accept()
			if err != nil {
				return
			}
			go io.Copy(io.Discard, c)
		}
	}()
	p := startPGProxy(t, server.Addr().String())
	message := []byte{0, 0, 0, 8, 0, 3, 0, 0} // a startup packet
	for range 100 {
		c, err := net.Dial("tcp", "127.0.0.1:"+p.port)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write(message); err != nil {
			t.Fatal(err)
		}
		go func() {
			for err := error(nil); err == nil; {
				_, err = c.Write([]byte{'S', 0, 0, 0, 4}) // Sync
			}
		}()
		time.Sleep(time.Millisecond)
		done := make(chan bool)
		go func() {
			p.cut()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("cut hangs")
		}
		c.Close()
	}
}
