package cluster

import (
	"strings"
	"testing"
)

// TestShutdownGoroutinesSelection pins the filter of the stuck-stop dump
// (AI-20270102-000001-001): goroutine 1 and the goroutines in a checkpoint,
// the buffer pool, WAL or a shutdown path are kept; idle network and timer
// goroutines are dropped.
func TestShutdownGoroutinesSelection(t *testing.T) {
	dump := strings.Join([]string{
		"SIGABRT: abort\nPC=0x47f1a1 m=0 sigcode=0",
		"goroutine 1 gp=0x1 m=nil [select]:\nmain.main()\n\t/src/cmd/goopg/main.go:10",
		"goroutine 7 [semacquire]:\ngithub.com/goopg/goopg/internal/access/transam/xlog.(*Checkpointer).run()",
		"goroutine 8 [IO wait]:\ninternal/poll.runtime_pollWait()\nnet.(*netFD).accept()",
		"goroutine 9 [sync.Mutex.Lock]:\ngithub.com/goopg/goopg/internal/storage.(*Pool).FlushAll()",
		"goroutine 10 [chan receive]:\ngithub.com/goopg/goopg/internal/postmaster.(*Server).Shutdown()",
		"goroutine 11 [sleep]:\ntime.Sleep()",
	}, "\n\n")
	got := shutdownGoroutines(dump)
	for _, want := range []string{"goroutine 1 ", "goroutine 7 ", "goroutine 9 ", "goroutine 10 "} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	for _, drop := range []string{"goroutine 8 ", "goroutine 11 ", "SIGABRT"} {
		if strings.Contains(got, drop) {
			t.Errorf("kept %q:\n%s", drop, got)
		}
	}
}
