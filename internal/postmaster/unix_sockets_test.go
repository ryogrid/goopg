package postmaster

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestUnixSocketLockAndListen pins M0095-0004b2's StreamServerPort port for
// AF_UNIX: the socket is <dir>/.s.PGSQL.<port> with unix_socket_permissions
// applied, CreateSocketLockFile writes <socket>.lock (pid, data directory,
// start time, port, socket directory), a lock owned by a live process is
// refused while a stale one (dead pid) is replaced, the socket accepts
// connections through the merged listener, and Close removes both files.
func TestUnixSocketLockAndListen(t *testing.T) {
	dir, err := os.MkdirTemp("", "gsock")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	const port = 54999
	sock := unixSocketName(dir, port)

	// A stale lock (a pid that cannot be alive) is replaced.
	if err := os.WriteFile(sock+".lock", []byte("2147483646\n/x\n0\n54999\n"+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := openUnixSocket(dir, port, 0o700, "", "/data", time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	lock, _ := os.ReadFile(sock + ".lock")
	want := strconv.Itoa(os.Getpid()) + "\n/data\n1700000000\n54999\n" + dir + "\n"
	if string(lock) != want {
		t.Fatalf("lock file = %q, want %q", lock, want)
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o700 || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket %s: %v %v", sock, fi, err)
	}

	// A lock held by a live process (pid 1 always is) is refused.
	other := filepath.Join(dir, "o")
	_ = os.Mkdir(other, 0o700)
	if err := os.WriteFile(unixSocketName(other, port)+".lock", []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = openUnixSocket(other, port, 0o777, "", "/data", time.Now())
	var lockErr *lockFileExistsError
	if !errors.As(err, &lockErr) || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("live lock owner: err = %v, want lock file already exists", err)
	}

	m := newMultiListener(&net.TCPAddr{Port: port}, u)
	go func() {
		c, err := net.Dial("unix", sock)
		if err == nil {
			_ = c.Close()
		}
	}()
	c, err := m.Accept()
	if err != nil {
		t.Fatalf("accept over the Unix socket: %v", err)
	}
	if _, ok := c.LocalAddr().(*net.UnixAddr); !ok {
		t.Fatalf("accepted connection is not a Unix connection: %T", c.LocalAddr())
	}
	_ = c.Close()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{sock, sock + ".lock"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s left after close: %v", p, err)
		}
	}
	if _, err := m.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("accept after close: %v", err)
	}
	if got := SplitSocketDirectories(" /a , \"/b\",, "); len(got) != 2 || got[0] != "/a" || got[1] != "/b" {
		t.Fatalf("SplitSocketDirectories = %q", got)
	}
	if p, err := ParseUnixSocketPermissions("0770"); err != nil || p != 0o770 {
		t.Fatalf("ParseUnixSocketPermissions(0770) = %v, %v", p, err)
	}
}
