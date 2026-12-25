package postmaster

// M0095-0004b2: client connections over Unix-domain sockets, as pqcomm.c's
// StreamServerPort does for AF_UNIX. For every unix_socket_directories entry
// the server creates <dir>/.s.PGSQL.<port>.lock (CreateSocketLockFile) and
// listens on <dir>/.s.PGSQL.<port>, with unix_socket_permissions and
// unix_socket_group applied to the socket file. listen_addresses = '' means
// no TCP listener at all, sockets only — pg_createsubscriber starts its
// target server that way and connects through the socket.

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/goopg/goopg/internal/common/fileperm"
)

// unixSocketPathMax is sizeof(sun_path) - 1 (UNIXSOCK_PATH_BUFLEN): 107 on Linux, 103 on macOS.
const unixSocketPathMax = len(syscall.RawSockaddrUnix{}.Path) - 1

// unixSocketName is UNIXSOCK_PATH: <dir>/.s.PGSQL.<port>.
func unixSocketName(dir string, port int) string {
	return filepath.Join(dir, ".s.PGSQL."+strconv.Itoa(port))
}

// unixSocket is one bound client socket and its lock file.
type unixSocket struct {
	net.Listener
	lockPath string
}

// Close closes the listener (Go unlinks the socket file) and removes the
// lock file, as RemoveSocketFiles / the lock-file cleanup do at exit.
func (u *unixSocket) Close() error {
	err := u.Listener.Close()
	_ = os.Remove(u.lockPath)
	return err
}

// createSocketLockFile is CreateSocketLockFile (miscinit.c CreateLockFile
// with isDDLock false): the lock file holds the pid, the data directory, the
// start time, the port and the socket directory. A lock whose pid is alive
// and not ours means another postmaster owns the socket; a stale one is
// removed and the create retried.
func createSocketLockFile(lockPath, dataDir, dir string, port int, started time.Time) error {
	content := fmt.Sprintf("%d\n%s\n%d\n%d\n%s\n", os.Getpid(), dataDir, started.Unix(), port, dir)
	for try := 0; ; try++ {
		f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, fileperm.File())
		if err == nil {
			_, werr := f.WriteString(content)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				_ = os.Remove(lockPath)
				return fmt.Errorf("could not write lock file \"%s\": %v", lockPath, errors.Join(werr, cerr))
			}
			return nil
		}
		if !errors.Is(err, os.ErrExist) || try >= 100 {
			return fmt.Errorf("could not create lock file \"%s\": %v", lockPath, err)
		}
		data, rerr := os.ReadFile(lockPath)
		if rerr != nil {
			continue // vanished in between: retry
		}
		first, _, _ := strings.Cut(string(data), "\n")
		pid, _ := strconv.Atoi(strings.TrimSpace(first))
		if pid > 0 && pid != os.Getpid() && pid != os.Getppid() && processAlive(pid) {
			return &lockFileExistsError{lockPath: lockPath, pid: pid, socket: strings.TrimSuffix(lockPath, ".lock")}
		}
		if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("could not remove old lock file \"%s\": %v", lockPath, err)
		}
	}
}

// lockFileExistsError is CreateLockFile's ERRCODE_LOCK_FILE_EXISTS for a
// socket lock owned by a live process.
type lockFileExistsError struct {
	lockPath, socket string
	pid              int
}

func (e *lockFileExistsError) Error() string {
	return fmt.Sprintf("lock file \"%s\" already exists (Is another postmaster (PID %d) using socket file \"%s\"?)",
		e.lockPath, e.pid, e.socket)
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// openUnixSocket binds one Unix-domain client socket in dir.
func openUnixSocket(dir string, port int, perm os.FileMode, group, dataDir string, started time.Time) (*unixSocket, error) {
	path := unixSocketName(dir, port)
	if len(path) > unixSocketPathMax {
		return nil, fmt.Errorf("Unix-domain socket path \"%s\" is too long (maximum %d bytes)", path, unixSocketPathMax)
	}
	lockPath := path + ".lock"
	if err := createSocketLockFile(lockPath, dataDir, dir, port, started); err != nil {
		return nil, err
	}
	// A socket file left by a crashed server whose lock we just replaced.
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		_ = os.Remove(lockPath)
		return nil, fmt.Errorf("could not bind Unix address \"%s\": %v", path, err)
	}
	fail := func(e error) (*unixSocket, error) {
		_ = ln.Close()
		_ = os.Remove(lockPath)
		return nil, e
	}
	if group != "" {
		gid, gerr := lookupGroupID(group)
		if gerr != nil {
			return fail(gerr)
		}
		if err := os.Chown(path, -1, gid); err != nil {
			return fail(fmt.Errorf("could not set group of file \"%s\": %v", path, err))
		}
	}
	if err := os.Chmod(path, perm); err != nil {
		return fail(fmt.Errorf("could not set permissions of file \"%s\": %v", path, err))
	}
	return &unixSocket{Listener: ln, lockPath: lockPath}, nil
}

// lookupGroupID resolves unix_socket_group: a group name, or a numeric gid.
func lookupGroupID(group string) (int, error) {
	if g, err := user.LookupGroup(group); err == nil {
		return strconv.Atoi(g.Gid)
	}
	if gid, err := strconv.Atoi(group); err == nil {
		return gid, nil
	}
	return 0, fmt.Errorf("group \"%s\" does not exist", group)
}

// ParseUnixSocketPermissions reads unix_socket_permissions as PG's integer
// GUC does (strtol base 0: "0777" is octal).
func ParseUnixSocketPermissions(v string) (os.FileMode, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 0, 32)
	if err != nil || n < 0 || n > 0o777 {
		return 0, fmt.Errorf("invalid value for parameter \"unix_socket_permissions\": \"%s\"", v)
	}
	return os.FileMode(n), nil
}

// SplitSocketDirectories splits unix_socket_directories (a comma-separated
// list; SplitDirectoriesString) into trimmed, unquoted entries.
func SplitSocketDirectories(v string) []string {
	var out []string
	for _, d := range strings.Split(v, ",") {
		d = strings.Trim(strings.TrimSpace(d), "\"")
		if d != "" {
			out = append(out, d)
		}
	}
	return out
}

// multiListener merges the server's listeners (TCP and Unix) into one, so
// the accept loop, its shutdown close and the control plane see a single
// listener. Addr is the TCP address, or the port alone (":5432") when the
// server listens on sockets only.
type multiListener struct {
	lns    []net.Listener
	addr   net.Addr
	conns  chan net.Conn
	errs   chan error
	closed chan struct{}
	once   sync.Once
}

func newMultiListener(addr net.Addr, lns ...net.Listener) *multiListener {
	m := &multiListener{lns: lns, addr: addr, conns: make(chan net.Conn), errs: make(chan error, len(lns)), closed: make(chan struct{})}
	for _, ln := range lns {
		go func(ln net.Listener) {
			for {
				c, err := ln.Accept()
				if err != nil {
					select {
					case <-m.closed:
					case m.errs <- err:
					}
					return
				}
				select {
				case m.conns <- c:
				case <-m.closed:
					_ = c.Close()
					return
				}
			}
		}(ln)
	}
	return m
}

func (m *multiListener) Accept() (net.Conn, error) {
	select {
	case c := <-m.conns:
		return c, nil
	case err := <-m.errs:
		return nil, err
	case <-m.closed:
		return nil, net.ErrClosed
	}
}

func (m *multiListener) Close() error {
	var err error
	m.once.Do(func() {
		close(m.closed)
		for _, ln := range m.lns {
			if e := ln.Close(); e != nil && err == nil {
				err = e
			}
		}
	})
	return err
}

func (m *multiListener) Addr() net.Addr { return m.addr }
