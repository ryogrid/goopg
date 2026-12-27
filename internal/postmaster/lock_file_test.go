package postmaster

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
)

// runWithLockFile runs a server on dir as goopg start does, with the lock file
// taken before, and returns its end.
func runWithLockFile(t *testing.T, dir string, immediate func() error) (context.CancelFunc, chan error) {
	t.Helper()
	if err := control.CreateDataDirLockFile(dir, control.PIDFile{PID: os.Getpid(), DataDir: dir, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	srv := New(Config{
		Address:         "127.0.0.1:0",
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		AcceptDeadline:  25 * time.Millisecond,
		DataDir:         dir,
		LockFileRecheck: 20 * time.Millisecond,
		OnStopImmediate: immediate,
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	select {
	case <-srv.Ready():
	case err := <-done:
		t.Fatal(err)
	}
	waitForLockFile(t, dir, "ready")
	return cancel, done
}

func waitForLockFile(t *testing.T, dir, want string) {
	t.Helper()
	var got []byte
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if got, _ = os.ReadFile(filepath.Join(dir, control.PIDFileName)); strings.Contains(string(got), want) {
			return
		}
	}
	t.Fatalf("postmaster.pid = %q, want %q in it", got, want)
}

func waitForEnd(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not end")
	}
}

// The shutdown checkpoint comes after Run. Until it is written the lock file
// stays, or a successor could start on a directory that is still written to.
func TestLockFileOutlivesRun(t *testing.T) {
	dir := t.TempDir()
	cancel, done := runWithLockFile(t, dir, nil)
	cancel()
	waitForEnd(t, done)
	waitForLockFile(t, dir, "stopping")
	if !control.OwnsDataDirLockFile(dir) {
		t.Error("postmaster.pid does not name this process any more")
	}
}

// ServerLoop's check of the lock file: when it is gone or another server's,
// the server stops as after SIGQUIT, and it leaves that file as it is.
func TestInvalidLockFileStopsTheServer(t *testing.T) {
	successor := fmt.Sprintf("%d\n", os.Getppid())
	for name, change := range map[string]func(path string) error{
		"removed": os.Remove,
		"replaced": func(path string) error {
			return os.WriteFile(path, []byte(successor), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var immediate atomic.Bool
			_, done := runWithLockFile(t, dir, func() error { immediate.Store(true); return nil })
			path := filepath.Join(dir, control.PIDFileName)
			if err := change(path); err != nil {
				t.Fatal(err)
			}
			waitForEnd(t, done)
			if !immediate.Load() {
				t.Error("not an immediate shutdown")
			}
			got, err := os.ReadFile(path)
			if name == "removed" && !os.IsNotExist(err) {
				t.Errorf("postmaster.pid was made again: %q", got)
			}
			if name == "replaced" && string(got) != successor {
				t.Errorf("the successor's postmaster.pid is now %q", got)
			}
		})
	}
}
