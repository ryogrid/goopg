// Package freeport gives test servers TCP ports that nothing else takes.
package freeport

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// The range of PostgreSQL's TAP tests (Cluster.pm). It lies below the ports
// that the kernel gives to connections: one of those could sit on the port of a
// server that is stopped for a moment.
const (
	lower = 10200
	upper = 32767
)

var (
	mu   sync.Mutex
	held []*os.File // a lock is held until the process ends
	last int
)

// lockDir is the same for all users of the machine, whatever their TMPDIR.
var lockDir = "/tmp/goopg-test-ports"

// Reserve returns a port on 127.0.0.1 that no other process that asks here
// gets while this one runs, and that nobody listens on.
func Reserve() (int, error) {
	mu.Lock()
	defer mu.Unlock()
	if err := os.MkdirAll(lockDir, 0o777); err != nil {
		return 0, err
	}
	_ = os.Chmod(lockDir, 0o777|os.ModeSticky)
	if last == 0 {
		last = lower + rand.IntN(upper-lower+1)
	}
	for range upper - lower + 1 {
		if last++; last > upper {
			last = lower
		}
		f, err := os.OpenFile(filepath.Join(lockDir, fmt.Sprint(last)), os.O_CREATE|os.O_RDWR, 0o666)
		if err != nil {
			continue // of another user
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil && free(last) {
			held = append(held, f)
			return last, nil
		}
		f.Close()
	}
	return 0, fmt.Errorf("no free port between %d and %d", lower, upper)
}

func free(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	return ln.Close() == nil
}
