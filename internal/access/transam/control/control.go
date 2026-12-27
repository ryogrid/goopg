// Package control implements the operator-facing control plane for
// the goopg server: a Unix-domain command socket plus a
// `postmaster.pid`-style file under the data directory. Together
// they replace the signal-driven `pg_ctl stop|reload|status`
// machinery upstream PostgreSQL relies on, per
// .ralph/specs/GOAL_AND_REQUIREMENTS.md §3.3.
//
// File layout:
//
//	<DataDir>/postmaster.pid       # text file, one value per line
//	<DataDir>/.goopg.ctl.sock      # Unix-domain command socket (see
//	                               # SocketPathFor for the over-long-path fallback)
//
// The pidfile carries everything `goopg status` needs without
// touching the socket: process pid, listen address, socket path,
// and a monotonic startup nonce. The socket carries everything that
// requires the running process to act (graceful shutdown, config
// reload).
package control

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage/file"
)

// PIDFileName is the filename goopg writes its pid metadata to,
// matching upstream's `postmaster.pid` so an operator familiar with
// PostgreSQL doesn't have to learn a new layout. The contents are
// goopg-specific (different field set), but the path is the same.
const PIDFileName = "postmaster.pid"

// SocketName is the relative path of the control socket inside the
// data directory. It starts with `.` so a casual `ls` of an
// upstream-shaped data directory doesn't show goopg-only files in
// the natural sort order, and short so that most data directories keep
// the socket inside themselves; SocketPathFor moves it out when the
// joined path would overflow sun_path.
const SocketName = ".goopg.ctl.sock"

// maxSocketPathLen is the longest Unix-domain socket path this package will
// bind. `sockaddr_un.sun_path` is 108 bytes on Linux and 104 on macOS, and
// the kernel needs the terminating NUL, so Go's net.Listen rejects a path of
// len >= sizeof(sun_path). 103 fits both.
const maxSocketPathLen = 103

// SocketPathFor returns where the control socket for dataDir is bound.
//
// Normally `<dataDir>/.goopg.ctl.sock`. When that path does not fit
// `sun_path`, the socket moves to a short, deterministic path in the system
// temp directory — `goopg-<first 16 hex of sha256(abs dataDir)>.ctl.sock` —
// instead of failing the whole server start. Before this, a data directory
// nested deeply enough (a nightly worktree `tmp/nightly-src-<run>/tmp/<case>/…`
// was the witness) made `goopg start` exit with "listen unix …: invalid
// argument" after the pidfile was already written.
//
// Clients never recompute this: `goopg stop|reload|status|checkpoint|promote`
// dial the `SocketPath` line of `postmaster.pid`, which records whichever path
// was chosen. The hash keys on the absolute data directory, so the fallback is
// stable across restarts of the same cluster and distinct between clusters;
// two servers on one data directory are already excluded by the pidfile.
// PostgreSQL has no counterpart (the control socket replaces pg_ctl's signal
// path); for its own client sockets PG simply refuses an over-long path
// ("Unix-domain socket path ... is too long").
func SocketPathFor(dataDir string) string {
	p := filepath.Join(dataDir, SocketName)
	if len(p) <= maxSocketPathLen {
		return p
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		abs = dataDir
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	name := "goopg-" + hex.EncodeToString(sum[:8]) + ".ctl.sock"
	fallback := filepath.Join(os.TempDir(), name)
	if len(fallback) > maxSocketPathLen {
		fallback = filepath.Join("/tmp", name)
	}
	return fallback
}

// PIDFile is the parsed contents of <DataDir>/postmaster.pid.
type PIDFile struct {
	PID        int
	DataDir    string
	StartedAt  time.Time
	ListenAddr string
	SocketPath string
	// SocketDir is the first Unix-domain client socket directory
	// (LOCK_FILE_LINE_SOCKET_DIR), empty when there is none.
	SocketDir string
	// Status is the LOCK_FILE_LINE_PM_STATUS value: "starting", "ready",
	// "standby" or "stopping"; empty is written as "starting".
	Status string
}

// Marshal renders postmaster.pid in PostgreSQL's layout (miscinit.c
// CreateLockFile + AddToDataDirLockFile, pidfile.h LOCK_FILE_LINE_*), so
// pg_ctl, pg_createsubscriber and Cluster.pm read it as they read PG's:
//
//  1. postmaster PID          5. first Unix-socket directory ("" — none)
//  2. data directory          6. first listen address
//  3. start time (epoch s)    7. shared-memory key and id
//  4. port                    8. status, padded to 8 ("ready   ")
//
// goopg's own fields follow: 9 the TCP listen address (host:port) and 10
// the control socket path, which `goopg stop|reload|…` dial. PG's readers
// index the first eight lines only. Before M0095-0004b1 the file held five
// goopg-only lines (millisecond start time, host:port, socket path), so
// pg_ctl -w never saw a ready server.
func (p PIDFile) Marshal() []byte {
	host, port := "", ""
	if h, pt, err := net.SplitHostPort(p.ListenAddr); err == nil {
		host, port = h, pt
	}
	status := p.Status
	if status == "" {
		status = "starting"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d\n", p.PID)
	fmt.Fprintf(&b, "%s\n", p.DataDir)
	fmt.Fprintf(&b, "%d\n", p.StartedAt.Unix())
	fmt.Fprintf(&b, "%s\n", port)
	fmt.Fprintf(&b, "%s\n", p.SocketDir)
	fmt.Fprintf(&b, "%s\n", host)
	fmt.Fprintf(&b, "%9d %9d\n", 0, 0)
	fmt.Fprintf(&b, "%-8s\n", status)
	fmt.Fprintf(&b, "%s\n", p.ListenAddr)
	fmt.Fprintf(&b, "%s\n", p.SocketPath)
	return []byte(b.String())
}

// ParsePIDFile reads <dir>/postmaster.pid into a PIDFile. Missing
// file returns os.ErrNotExist so callers can distinguish "no
// running server" from "corrupt pidfile". It reads the PG layout Marshal
// writes and the five-line one older goopg builds wrote (millisecond
// start time, host:port, control socket).
func ParsePIDFile(dir string) (PIDFile, error) {
	path := filepath.Join(dir, PIDFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		return PIDFile{}, err
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) < 5 {
		return PIDFile{}, fmt.Errorf("%s: expected at least 5 lines, got %d", path, len(lines))
	}
	pid, err := strconv.Atoi(lines[0])
	if err != nil {
		return PIDFile{}, fmt.Errorf("%s: bad pid line %q: %w", path, lines[0], err)
	}
	started, err := strconv.ParseInt(lines[2], 10, 64)
	if err != nil {
		return PIDFile{}, fmt.Errorf("%s: bad start-time line %q: %w", path, lines[2], err)
	}
	if len(lines) >= 10 {
		return PIDFile{
			PID:        pid,
			DataDir:    lines[1],
			StartedAt:  time.Unix(started, 0),
			ListenAddr: lines[8],
			SocketPath: lines[9],
			SocketDir:  lines[4],
			Status:     strings.TrimSpace(lines[7]),
		}, nil
	}
	return PIDFile{
		PID:        pid,
		DataDir:    lines[1],
		StartedAt:  time.UnixMilli(started),
		ListenAddr: lines[3],
		SocketPath: lines[4],
	}, nil
}

// WritePIDFile atomically writes a pidfile under dir, replacing any
// existing one. Atomicity matters because `goopg status` may race
// with startup.
func WritePIDFile(dir string, p PIDFile) error {
	if err := os.MkdirAll(dir, fileperm.Dir()); err != nil {
		return fmt.Errorf("control: mkdir %q: %w", dir, err)
	}
	path := filepath.Join(dir, PIDFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, p.Marshal(), fileperm.File()); err != nil {
		return fmt.Errorf("control: write pidfile tempfile: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("control: rename pidfile: %w", err)
	}
	return nil
}

// LockFileError is a CreateDataDirLockFile refusal that carries an
// errhint: the data directory's postmaster.pid names a live process or
// is empty (ERRCODE_LOCK_FILE_EXISTS), or a stale one cannot be
// removed. Message and Hint are PG's errmsg/errhint text (CreateLockFile).
type LockFileError struct {
	Message string
	Hint    string
}

func (e *LockFileError) Error() string { return e.Message }

// CreateDataDirLockFile is PG's CreateDataDirLockFile (miscinit.c
// CreateLockFile with isDDLock): it creates <dir>/postmaster.pid with
// O_EXCL before the server touches the data directory, so a second
// server started on a directory that a live one owns stops at once
// instead of running crash recovery against it, checkpointing into its
// WAL and overwriting (and on exit deleting) its pidfile. A lock file
// whose pid is dead — or is our own, our parent's, or PG_GRANDPARENT_PID
// (a pid recycled after a reboot) — is stale: it is removed and the
// create retried, as upstream does. The file first holds only the pid,
// data directory and start time; WritePIDFile later replaces it with the
// listen address and socket path once the listener is bound.
//
// Upstream's orphaned-shared-memory probe (PGSharedMemoryIsInUse) has no
// counterpart: goopg backends are goroutines of the server process, so a
// dead server pid leaves no backend behind.
func CreateDataDirLockFile(dir string, p PIDFile) error {
	path := filepath.Join(dir, PIDFileName)
	myPID := os.Getpid()
	myParent := os.Getppid()
	myGrandparent, _ := strconv.Atoi(os.Getenv("PG_GRANDPARENT_PID"))
	for ntries := 0; ; ntries++ {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, fileperm.File())
		if err == nil {
			if _, werr := f.Write(p.Marshal()); werr != nil {
				_ = f.Close()
				_ = os.Remove(path)
				return fmt.Errorf("could not write lock file %q: %w", PIDFileName, werr)
			}
			if serr := file.Sync(f); serr != nil {
				_ = f.Close()
				_ = os.Remove(path)
				return fmt.Errorf("could not write lock file %q: %w", PIDFileName, serr)
			}
			return f.Close()
		}
		if (!errors.Is(err, os.ErrExist) && !errors.Is(err, os.ErrPermission)) || ntries > 100 {
			return fmt.Errorf("could not create lock file %q: %w", PIDFileName, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // removed since the create failed; try again
			}
			return fmt.Errorf("could not open lock file %q: %w", PIDFileName, err)
		}
		if len(data) == 0 {
			return &LockFileError{
				Message: fmt.Sprintf("lock file %q is empty", PIDFileName),
				Hint:    "Either another server is starting, or the lock file is the remnant of a previous server startup crash.",
			}
		}
		encoded := leadingInt(string(data))
		otherPID := encoded
		if otherPID < 0 {
			otherPID = -otherPID
		}
		if otherPID <= 0 {
			return fmt.Errorf("bogus data in lock file %q: %q", PIDFileName, string(data))
		}
		if otherPID != myPID && otherPID != myParent && otherPID != myGrandparent {
			kerr := syscall.Kill(otherPID, 0)
			if kerr == nil || (!errors.Is(kerr, syscall.ESRCH) && !errors.Is(kerr, syscall.EPERM)) {
				who := "postmaster"
				if encoded < 0 {
					who = "postgres"
				}
				return &LockFileError{
					Message: fmt.Sprintf("lock file %q already exists", PIDFileName),
					Hint:    fmt.Sprintf("Is another %s (PID %d) running in data directory %q?", who, otherPID, dir),
				}
			}
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return &LockFileError{
				Message: fmt.Sprintf("could not remove old lock file %q: %v", PIDFileName, err),
				Hint:    "The file seems accidentally left over, but it could not be removed. Please remove the file by hand and try again.",
			}
		}
	}
}

// leadingInt is atoi(3): the optionally signed decimal prefix of s after
// leading whitespace, 0 when there is none.
func leadingInt(s string) int {
	s = strings.TrimLeft(s, " \t\n\v\f\r")
	end := 0
	if end < len(s) && (s[end] == '-' || s[end] == '+') {
		end++
	}
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	n, _ := strconv.Atoi(s[:end])
	return n
}

// OwnsDataDirLockFile reports whether <dir>/postmaster.pid names this
// process.
func OwnsDataDirLockFile(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, PIDFileName))
	return err == nil && leadingInt(string(data)) == os.Getpid()
}

// UpdateDataDirLockFile is AddToDataDirLockFile: it changes the lines of the
// lock file that this process holds. A file that is gone, or that names
// another server, is left as it is.
func UpdateDataDirLockFile(dir string, p PIDFile) error {
	if !OwnsDataDirLockFile(dir) {
		return fmt.Errorf("lock file %q does not belong to this server", PIDFileName)
	}
	return WritePIDFile(dir, p)
}

// RecheckDataDirLockFile is miscinit.c's function of that name: false means
// that the lock file was removed or names another process, and the server
// must stop before it damages what a successor writes. An error of another
// kind is reported and does not count.
func RecheckDataDirLockFile(dir string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, PIDFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, fmt.Errorf("could not open file %q: %w", PIDFileName, err)
		}
		return true, fmt.Errorf("could not open file %q: %w; continuing anyway", PIDFileName, err)
	}
	if pid := leadingInt(string(data)); pid != os.Getpid() {
		return false, fmt.Errorf("lock file %q contains wrong PID: %d instead of %d", PIDFileName, pid, os.Getpid())
	}
	return true, nil
}

// RemoveDataDirLockFile removes <dir>/postmaster.pid when it still names
// this process — the lock file's on_proc_exit unlink (UnlinkLockFiles).
// A file another process has since written is left alone.
func RemoveDataDirLockFile(dir string) error {
	if !OwnsDataDirLockFile(dir) {
		return nil
	}
	return RemovePIDFile(dir)
}

// RemovePIDFile clears the pidfile. Missing file is not an error —
// the operator may have already deleted it manually.
func RemovePIDFile(dir string) error {
	err := os.Remove(filepath.Join(dir, PIDFileName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ProcessAlive reports whether the process named in pid is still
// running. On Linux, kill(pid, 0) returns nil for live processes
// and ESRCH for missing ones.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	// EPERM means the process exists but is owned by another user;
	// still alive as far as goopg status cares.
	return errors.Is(err, syscall.EPERM)
}

// Listener accepts control-plane commands on a Unix domain socket.
// One Listener owns one socket file; Close removes the file and
// stops accepting new connections.
type Listener struct {
	path string
	ln   net.Listener
	stop chan struct{}
	wg   sync.WaitGroup

	// OnStop is invoked when a client sends STOP. The listener does
	// not close itself — the caller is expected to trigger their
	// shutdown sequence (typically by cancelling the server
	// context), which then drains the listener.
	OnStop func() error
	// OnStopImmediate is invoked when a client sends STOPIMMEDIATE
	// (`goopg stop -mode immediate`). Unlike OnStop, the handler must
	// NOT run any shutdown checkpoint: it tears the server down leaving
	// pg_control's State at DB_IN_PRODUCTION so external tools
	// (pg_resetwal/pg_rewind/pg_controldata) observe an unclean cluster
	// that needs recovery — mirroring upstream's immediate (SIGQUIT)
	// shutdown. The pidfile/socket are still removed on the way out, so
	// a subsequent reset/start does not trip the lock-file guard. nil
	// falls back to the graceful OnStop path. (M0110-0004 / RW-002 b.)
	OnStopImmediate func() error
	// PMStatus reports the postmaster.pid status line PostgreSQL keeps
	// (LOCK_FILE_LINE_PM_STATUS): "starting", "ready" (accepting
	// connections, including a consistent hot standby) or "standby" (in
	// recovery with hot_standby = off). PMSTATUS returns it; nil means
	// "ready". pg_ctl start -w waits for ready or standby.
	PMStatus func() string
	// OnReload is invoked when a client sends RELOAD. Should be
	// fast; v0's only consumer is a no-op.
	OnReload func() error
	// OnCheckpoint is invoked when a client sends CHECKPOINT.
	// Same semantics as the SQL `CHECKPOINT` verb — runs a
	// synchronous IMMEDIATE checkpoint and only replies once
	// the marker is durable. Slow by design; the client-side
	// timeout in `goopg ctl checkpoint` is generous.
	OnCheckpoint func() error
	// OnPromote is invoked when a client sends PROMOTE. The
	// handler is responsible for draining pending WAL replay,
	// removing `<DataDir>/standby.signal`, and switching the
	// runtime out of standby mode. Reply is delivered only after
	// the handler returns, so `goopg promote` blocks until the
	// promotion is durable. Slow by design — the read deadline
	// is dropped just like CHECKPOINT.
	//
	// nil means the server can't be promoted (the v0 default for
	// non-standby starts). The PROMOTE command then errors with
	// "promote not configured" so `goopg promote` against a
	// primary can't accidentally hang or no-op silently.
	OnPromote func() error
}

// NewListener binds a control-plane Unix domain socket at path.
// Existing socket files are unlinked first; this is safe because a
// stale socket from a crashed previous run is the common case.
func NewListener(path string) (*Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), fileperm.Dir()); err != nil {
		return nil, fmt.Errorf("control: mkdir for socket: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("control: remove stale socket: %w", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("control: listen %q: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("control: chmod socket: %w", err)
	}
	return &Listener{
		path: path,
		ln:   ln,
		stop: make(chan struct{}),
	}, nil
}

// Path returns the socket path.
func (l *Listener) Path() string { return l.path }

// Serve accepts connections in a loop until Close is called.
// Returns nil on a clean Close, or the underlying accept error.
func (l *Listener) Serve() error {
	for {
		conn, err := l.ln.Accept()
		if err != nil {
			select {
			case <-l.stop:
				return nil
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			l.handleConn(conn)
		}()
	}
}

// Close stops the listener and removes the socket file. Pending
// handlers drain.
func (l *Listener) Close() error {
	close(l.stop)
	err := l.ln.Close()
	l.wg.Wait()
	_ = os.Remove(l.path)
	return err
}

func (l *Listener) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		return
	}
	cmd := strings.TrimSpace(line)
	switch cmd {
	case "PING":
		_, _ = conn.Write([]byte("OK\n"))
	case "PMSTATUS":
		status := "ready"
		if l.PMStatus != nil {
			status = l.PMStatus()
		}
		_, _ = conn.Write([]byte(status + "\n"))
	case "STOP":
		_, _ = conn.Write([]byte("OK\n"))
		if l.OnStop != nil {
			_ = l.OnStop()
		}
	case "STOPIMMEDIATE":
		// Reply before invoking the handler (same ordering as STOP) so
		// the client sees OK even though the server is about to tear
		// down without a checkpoint. Falls back to OnStop if no
		// immediate handler is wired.
		_, _ = conn.Write([]byte("OK\n"))
		switch {
		case l.OnStopImmediate != nil:
			_ = l.OnStopImmediate()
		case l.OnStop != nil:
			_ = l.OnStop()
		}
	case "RELOAD":
		if l.OnReload != nil {
			if err := l.OnReload(); err != nil {
				fmt.Fprintf(conn, "ERR %s\n", err.Error())
				return
			}
		}
		_, _ = conn.Write([]byte("OK\n"))
	case "CHECKPOINT":
		// Drop the read deadline — a checkpoint can take
		// arbitrarily long if there are many dirty pages and
		// the spread completion target is high. The CLI side
		// handles its own client timeout.
		_ = conn.SetReadDeadline(time.Time{})
		if l.OnCheckpoint == nil {
			fmt.Fprintf(conn, "ERR checkpoint not configured\n")
			return
		}
		if err := l.OnCheckpoint(); err != nil {
			fmt.Fprintf(conn, "ERR %s\n", err.Error())
			return
		}
		_, _ = conn.Write([]byte("OK\n"))
	case "PROMOTE":
		// Same deadline-dropping rationale as CHECKPOINT —
		// promotion has to drain in-flight WAL replay, which
		// can take seconds on a busy standby.
		_ = conn.SetReadDeadline(time.Time{})
		if l.OnPromote == nil {
			fmt.Fprintf(conn, "ERR promote not configured\n")
			return
		}
		if err := l.OnPromote(); err != nil {
			fmt.Fprintf(conn, "ERR %s\n", err.Error())
			return
		}
		_, _ = conn.Write([]byte("OK\n"))
	default:
		fmt.Fprintf(conn, "ERR unknown command %q\n", cmd)
	}
}

// Send connects to the control socket at path, sends one command
// line, and reads the single-line reply. Returns the reply with a
// trailing newline stripped.
func Send(path, cmd string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write([]byte(cmd + "\n")); err != nil {
		return "", err
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\n"), nil
}
