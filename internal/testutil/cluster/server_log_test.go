package cluster

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestServerWritesLogFileItself: a line the server has logged must be in the
// file before anything the server does next can be seen. Only a server that has
// the file as its stderr gives that; with a pipe the test process copies, the
// conflicts of 013_partition were missing from the log after the catch-up.
func TestServerWritesLogFileItself(t *testing.T) {
	c := startLogTestCluster(t)
	pid := serverPID(t, c)
	for _, fd := range []string{"1", "2"} {
		got, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd))
		if err != nil {
			t.Fatal(err)
		}
		if got != c.LogPath() {
			t.Errorf("fd %s of the server is %s, want %s", fd, got, c.LogPath())
		}
	}

	// Kill returns only once the server, not just its wrapper, is gone.
	if err := c.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("server %d after Kill: %v, want ESRCH", pid, err)
	}
}

// TestServerDiesWithTestProcess starts a server in a child test process, kills
// that process and expects the server to go too.
func TestServerDiesWithTestProcess(t *testing.T) {
	if os.Getenv("GOOPG_CLUSTER_ORPHAN_CHILD") != "" {
		c := startLogTestCluster(t)
		fmt.Printf("\nserver %d\n", serverPID(t, c))
		time.Sleep(5 * time.Minute)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestServerDiesWithTestProcess$")
	cmd.Env = append(os.Environ(), "GOOPG_CLUSTER_ORPHAN_CHILD=1", "TMPDIR="+t.TempDir())
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := 0
	for sc := bufio.NewScanner(out); pid == 0 && sc.Scan(); {
		_, _ = fmt.Sscanf(sc.Text(), "server %d", &pid)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if pid == 0 {
		t.Fatal("the child started no server")
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Errorf("server %d outlived the test process that started it", pid)
}

func startLogTestCluster(t *testing.T) *Cluster {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a server")
	}
	c, err := New("server-log", Options{RepoRoot: repoRoot(t), DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Kill() })
	return c
}

// serverPID is the server's own pid, not that of the `go run` wrapper.
func serverPID(t *testing.T, c *Cluster) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c.DataDir(), "postmaster.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.SplitN(string(b), "\n", 2)[0])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}
