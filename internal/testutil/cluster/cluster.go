package cluster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"syscall"

	_ "github.com/lib/pq"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/testutil/freeport"
	"github.com/goopg/goopg/internal/testutil/serverbin"
	"github.com/goopg/goopg/internal/testutil/util"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// ShutdownMode mirrors pg_ctl's smart/fast/immediate vocabulary.
type ShutdownMode string

const (
	ShutdownSmart     ShutdownMode = "smart"
	ShutdownFast      ShutdownMode = "fast"
	ShutdownImmediate ShutdownMode = "immediate"
)

// Options controls cluster creation.
type Options struct {
	RepoRoot     string
	DataDir      string
	ListenAddr   string
	GoopgCommand []string // default: the binary of serverbin.Path
	PSQLPath     string   // default: "psql"
	PGbenchPath  string   // default: "pgbench"
	User         string   // default: "postgres"
	Database     string   // default: "postgres"
	StartupWait  time.Duration
	ShutdownWait time.Duration
	// InitArgs are extra arguments appended to `goopg init -D <dir>` (e.g.
	// "--data-checksums"). Empty by default, so a plain cluster inits exactly
	// as before.
	InitArgs []string
	// SyncInit forces the durability fsync pass of `goopg init` (i.e. does
	// NOT pass --no-sync). Default false: test clusters are throwaway, so
	// init skips the recursive fsync, matching upstream pg_regress /
	// PostgreSQL::Test::Cluster behavior. Set true in crash-recovery /
	// restart-durability tests that assert on-disk state across a kill
	// (durability allowlist: ci/design/test-gate-speedups/02 §4).
	SyncInit bool
	// SyncRuntime keeps the server's runtime durability syncs on (i.e. does
	// NOT append `fsync = off` to postgresql.conf). Default false: throwaway
	// test servers run with fsync=off, matching upstream
	// PostgreSQL::Test::Cluster (Cluster.pm writes `fsync = off` into every
	// test instance). Set true together with SyncInit in the durability
	// allowlist families.
	SyncRuntime bool
}

// Cluster is a single goopg test instance (multi-cluster orchestration is
// intentionally deferred in M0004).
type Cluster struct {
	name         string
	repoRoot     string
	dataDir      string
	listenAddr   string
	goopgCommand []string
	psqlPath     string
	pgbenchPath  string
	user         string
	database     string
	startupWait  time.Duration
	shutdownWait time.Duration
	logPath      string
	initArgs     []string
	syncInit     bool
	syncRuntime  bool
	startArgs    []string

	mu     sync.Mutex
	cmd    *exec.Cmd
	exited chan struct{} // closed when the last started process group has exited
}

// BackgroundPSQL is a long-lived psql session started by StartPSQL.
type BackgroundPSQL struct {
	cmd *exec.Cmd
}

// SetStartArgs sets extra `goopg start` arguments for every later Start —
// e.g. Cluster.pm's `--cluster-name=<node>`, which it passes on the command
// line so a base backup does not carry it to standbys.
func (c *Cluster) SetStartArgs(args ...string) { c.startArgs = append([]string(nil), args...) }

// New builds a cluster handle.
func New(name string, opts Options) (*Cluster, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("cluster name is required")
	}
	if strings.TrimSpace(opts.RepoRoot) == "" {
		return nil, errors.New("RepoRoot is required")
	}
	listen := opts.ListenAddr
	if strings.TrimSpace(listen) == "" {
		p, err := freeport.Reserve()
		if err != nil {
			return nil, err
		}
		listen = fmt.Sprintf("127.0.0.1:%d", p)
	}
	dataDir := opts.DataDir
	if strings.TrimSpace(dataDir) == "" {
		dataDir = filepath.Join(opts.RepoRoot, "tmp", "clusters", name)
	}
	psql := opts.PSQLPath
	if strings.TrimSpace(psql) == "" {
		psql = "psql"
	}
	pgbench := opts.PGbenchPath
	if strings.TrimSpace(pgbench) == "" {
		pgbench = "pgbench"
	}
	user := opts.User
	if strings.TrimSpace(user) == "" {
		user = "postgres"
	}
	db := opts.Database
	if strings.TrimSpace(db) == "" {
		db = "postgres"
	}
	startup := opts.StartupWait
	if startup <= 0 {
		startup = defaultStartupWait
	}
	startup = startupWaitFromEnv(startup, os.Getenv("PGCTLTIMEOUT"))
	shutdown := opts.ShutdownWait
	if shutdown <= 0 {
		shutdown = 20 * time.Second
	}
	return &Cluster{
		name:         name,
		repoRoot:     opts.RepoRoot,
		dataDir:      dataDir,
		listenAddr:   listen,
		goopgCommand: opts.GoopgCommand,
		psqlPath:     psql,
		pgbenchPath:  pgbench,
		user:         user,
		database:     db,
		startupWait:  startup,
		shutdownWait: shutdown,
		logPath:      filepath.Join(dataDir, "cluster.log"),
		// The locale of the environment must not decide the result of a test.
		initArgs:     append([]string{"--locale=C"}, opts.InitArgs...),
		syncInit:     opts.SyncInit,
		syncRuntime:  opts.SyncRuntime,
	}, nil
}

func (c *Cluster) Name() string       { return c.name }
func (c *Cluster) DataDir() string    { return c.dataDir }
func (c *Cluster) ListenAddr() string { return c.listenAddr }

// User is the role the cluster's psql and lib/pq helpers connect as.
func (c *Cluster) User() string { return c.user }
func (c *Cluster) LogPath() string    { return c.logPath }

// DSN returns a lib/pq connection string for the cluster's user/database.
// QueryWithOptions builds this same string internally, but Cluster.Query opens
// a FRESH connection per call; tests that need one session spanning several
// statements — COPY FROM STDIN followed by pg_stat_force_next_flush() and the
// pg_stat_get_* counters, which are per-session — build their database/sql
// client from this.
func (c *Cluster) DSN() string {
	host, port, _ := splitHostPort(c.listenAddr)
	return fmt.Sprintf("host=%s port=%s user=%s dbname=%s sslmode=disable", host, port, c.user, c.database)
}

// Init prepares the cluster's data directory: `goopg init -D <dir>` (plus any
// configured InitArgs). Unless SyncInit is set, init runs with --no-sync (the
// data dir is throwaway; upstream pg_regress/Cluster.pm do the same), and
// unless SyncRuntime is set, `fsync = off` is appended to the generated
// postgresql.conf (Cluster.pm:685's move). Durability-asserting tests set
// both (ci/design/test-gate-speedups/02 §4).
func (c *Cluster) Init() error {
	if err := c.initDataDir(); err != nil {
		return err
	}
	if !c.syncRuntime {
		if err := c.AppendPostgresqlConf("fsync = off"); err != nil {
			return fmt.Errorf("append fsync=off: %w", err)
		}
	}
	// As pg_regress has it.
	if err := c.AppendPostgresqlConf("max_prepared_transactions = 10"); err != nil {
		return fmt.Errorf("append max_prepared_transactions: %w", err)
	}
	return nil
}

// initDataDir materializes the data directory: normally a re-identified copy
// of the per-process init template (template.go); a direct `goopg init` run
// when SyncInit is set (durability tests must exercise the real init path),
// when the argument set is refused by the cache, or when the template path
// fails for any reason (a cache problem must never fail a test).
func (c *Cluster) initDataDir() error {
	if !c.syncInit {
		if ok, err := c.initFromTemplate(); ok {
			return nil
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "cluster %s: init template unusable (%v); falling back to direct init\n", c.name, err)
		}
	}
	args := []string{"init", "-D", c.dataDir}
	if !c.syncInit {
		args = append(args, "--no-sync")
	}
	args = append(args, c.initArgs...)
	res, err := c.runGoopgTimeout(initTimeout, args...)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		// The exit status tells a kill (cgroup cap, signal) from an init
		// error, whose stderr may hold only the auth notice.
		return fmt.Errorf("init failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// Start runs `goopg start` in the background and waits until status reports
// "running".
func (c *Cluster) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != nil && c.cmd.Process != nil {
		return errors.New("cluster already started")
	}
	if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.logPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(c.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	goopg, err := c.command()
	if err != nil {
		_ = f.Close()
		return err
	}
	args := append(append([]string{}, goopg[1:]...), "start", "-D", c.dataDir, "-listen", c.listenAddr)
	args = append(args, c.startArgs...)
	cmd := exec.Command(goopg[0], args...)
	cmd.Dir = c.repoRoot
	if _, set := os.LookupEnv(mmgr.ClobberFreedMemoryEnv); !set {
		cmd.Env = append(os.Environ(), mmgr.ClobberFreedMemoryEnv+"=1")
	}
	// The server writes the file itself. Through a pipe that this process
	// copies, a line reaches the file some time after the server went on, so a
	// test that waits for the server's effect and then reads the log missed it,
	// and a copy that stalled stopped the server's own writes.
	cmd.Stdout = f
	cmd.Stderr = f
	logStart := int64(0)
	if fi, err := f.Stat(); err == nil {
		logStart = fi.Size()
	}
	// M0106-0010 batched-55: put the goopg server (and any subprocesses such
	// as the `go run` wrapper's child binary, walwriter, checkpointer, …)
	// into a dedicated process group so Kill() can SIGKILL the whole group
	// at once. Without this, `go run` exits but the spawned binary keeps
	// listening on the goopg port and silently absorbs post-failover
	// INSERTs that should have been routed to the promoted PG standby
	// (see TestE2E_FailoverGoopgToPG/async).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		return err
	}
	release := killGroupWithParent(cmd.Process.Pid)
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		waitGroupGone(cmd.Process.Pid, 30*time.Second)
		release()
		_ = f.Close()
		c.keepLogCopy(logStart)
		close(exited)
	}()
	c.cmd = cmd
	c.exited = exited

	deadline := time.Now().Add(c.startupWait)
	for time.Now().Before(deadline) {
		status, _, err := c.Status()
		if err == nil && status == 0 && c.pmStatus() != "starting" {
			return nil
		}
		select {
		case <-exited:
			// The server is gone, so forget it: like pg_ctl, a later Start
			// may try again (a test that expects a startup FATAL fixes the
			// configuration and restarts). M0149-0039.
			c.cmd, c.exited = nil, nil
			return fmt.Errorf("start failed; process exited early (see %s)%s",
				c.logPath, c.startFailureLogTail())
		default:
		}
		time.Sleep(50 * time.Millisecond)
	}
	tail := c.startFailureLogTail()
	mem := cgroupMemoryNote(cmd.Process.Pid)
	return fmt.Errorf("start timeout after %s (see %s)%s%s%s",
		c.startupWait, c.logPath, tail, mem, c.stuckStartStacks(cmd, exited))
}

// killGroupWithParent kills process group pgid once this process is gone, so a
// test binary that dies without its cleanup (a -timeout panic, a SIGKILL)
// leaves no server behind. A shell waits for the end of a pipe that only this
// process holds open. release ends the watch.
func killGroupWithParent(pgid int) (release func()) {
	w := exec.Command("/bin/sh", "-c", `read _; kill -s KILL -- "-$1"`, "sh", strconv.Itoa(pgid))
	w.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := w.StdinPipe()
	if err != nil {
		return func() {}
	}
	if err := w.Start(); err != nil {
		_ = stdin.Close()
		return func() {}
	}
	return func() {
		_ = w.Process.Kill()
		_ = w.Wait()
	}
}

// waitGroupGone waits until no process is left in group pgid: the `go run`
// wrapper can be gone before the server it started.
func waitGroupGone(pgid int, timeout time.Duration) {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return
		}
	}
}

// keepLogCopy stores what the finished server logged, from offset on, in
// /tmp/goopg_cluster_debug, where it outlives the test's directory.
func (c *Cluster) keepLogCopy(offset int64) {
	src, err := os.Open(c.logPath)
	if err != nil {
		return
	}
	defer src.Close()
	if _, err := src.Seek(offset, io.SeekStart); err != nil {
		return
	}
	const dir = "/tmp/goopg_cluster_debug"
	_ = os.MkdirAll(dir, 0o755)
	dst, err := os.Create(filepath.Join(dir, c.name+".log"))
	if err != nil {
		return
	}
	defer dst.Close()
	_, _ = io.Copy(dst, src)
}

// defaultStartupWait is the start budget when Options.StartupWait is unset.
const defaultStartupWait = 20 * time.Second

// startupWaitFromEnv raises a start budget to PGCTLTIMEOUT seconds when that
// is set and longer — pg_ctl's own override of its 60 s DEFAULT_WAIT
// (src/bin/pg_ctl/pg_ctl.c), which PG's TAP suites rely on when a host runs
// slow. Only a normal start budget (at least the default) is raised: a test
// that sets a deliberately short one to provoke a timeout keeps it.
//
// The nightly testport lane exports PGCTLTIMEOUT=60 (M-NIGHTLY
// AI-20261023-005128-001): under that lane's co-load a server's start, still
// progressing through the catalog-heap reload, overran the 20 s budget its
// test had set — ~2 s on an idle host — and was reported as a regression.
func startupWaitFromEnv(budget time.Duration, env string) time.Duration {
	if env == "" || budget < defaultStartupWait {
		return budget
	}
	secs, err := strconv.Atoi(strings.TrimSpace(env))
	if err != nil || secs <= 0 {
		return budget
	}
	if d := time.Duration(secs) * time.Second; d > budget {
		return d
	}
	return budget
}

// cgroupMemoryNote reports the memory state of the server's cgroup v2 at a
// start timeout: usage against memory.high/max, how often the group crossed
// memory.high (each crossing throttles its allocations), and the PSI stall
// lines. A unit held at memory.high stalls every allocation of a starting
// server (the nightly lanes run under high=6G, servers under GOMEMLIMIT 5GiB).
// Best-effort: no cgroup v2 degrades to "".
func cgroupMemoryNote(pid int) string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return ""
	}
	var rel string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if r, ok := strings.CutPrefix(line, "0::"); ok {
			rel = r
		}
	}
	if rel == "" {
		return ""
	}
	dir := filepath.Join("/sys/fs/cgroup", rel)
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "?"
		}
		return strings.TrimSpace(string(b))
	}
	highEvents := "?"
	for line := range strings.SplitSeq(read("memory.events"), "\n") {
		if v, ok := strings.CutPrefix(line, "high "); ok {
			highEvents = v
		}
	}
	return fmt.Sprintf("\n--- cgroup %s: memory.current=%s memory.high=%s memory.max=%s high-events=%s ---\n%s",
		rel, read("memory.current"), read("memory.high"), read("memory.max"), highEvents, read("memory.pressure"))
}

// stuckStartWait bounds how long a timed-out start waits for the server to
// write its SIGQUIT goroutine dump and exit.
const stuckStartWait = 5 * time.Second

// stuckStartStacksBytes caps the stacks inlined into a start timeout.
const stuckStartStacksBytes = 12 << 10

// stuckStartStacks makes a timed-out server say where it is stuck. goopg
// leaves SIGQUIT to the Go runtime, which writes every goroutine's stack to
// stderr — cluster.log — and exits. The stacks that locate a stuck start are
// goroutine 1, which runs runStart and initdb.Open, and the goroutines
// initdb.Open spawned; they are inlined, because the log is deleted with the
// run (startFailureLogTail).
//
// WHY: TestPort_IsolationClusterConflict and InsertConflictDoUpdate3 timed
// out on the 2026-10-20 nightly with cluster.log ending at "loaded
// postgresql.conf" — inside initdb.Open, which finishes in ~0.1 s on a quiet
// host — and neither reproduces alone (AI-20261020-013101-003/-004).
//
// Best-effort: a missing or empty dump degrades to a note, never to an error
// that replaces the timeout.
func (c *Cluster) stuckStartStacks(cmd *exec.Cmd, exited <-chan struct{}) string {
	if cmd == nil || cmd.Process == nil || c.logPath == "" {
		return ""
	}
	before := int64(0)
	if fi, err := os.Stat(c.logPath); err == nil {
		before = fi.Size()
	}
	// The whole group, as Kill does, so a `go run` wrapper's child dumps too.
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		pgid = cmd.Process.Pid
	}
	if err := syscall.Kill(-pgid, syscall.SIGQUIT); err != nil {
		return fmt.Sprintf("\n--- no goroutine dump: SIGQUIT: %v ---", err)
	}
	select {
	case <-exited:
	case <-time.After(stuckStartWait):
	}
	data, err := os.ReadFile(c.logPath)
	if err != nil || int64(len(data)) <= before {
		return "\n--- no goroutine dump in cluster.log after SIGQUIT ---"
	}
	stacks := startupGoroutines(string(data[before:]))
	if stacks == "" {
		return "\n--- SIGQUIT output holds no goroutine 1 or initdb stack ---"
	}
	if len(stacks) > stuckStartStacksBytes {
		stacks = stacks[:stuckStartStacksBytes] + "\n…(truncated)"
	}
	return "\n--- stuck-start goroutines (SIGQUIT) ---\n" + stacks + "\n--- end goroutines ---"
}

// startupGoroutines selects, from a Go runtime goroutine dump, goroutine 1
// and every goroutine with an internal/initdb frame. Blocks are separated by
// blank lines and open with "goroutine N [state]:" ("goroutine N gp=… [state]:"
// under GOTRACEBACK's crash detail).
func startupGoroutines(dump string) string {
	var keep []string
	for block := range strings.SplitSeq(dump, "\n\n") {
		block = strings.TrimSpace(block)
		if !strings.HasPrefix(block, "goroutine ") {
			continue
		}
		if strings.HasPrefix(block, "goroutine 1 ") || strings.Contains(block, "/internal/initdb.") {
			keep = append(keep, block)
		}
	}
	return strings.Join(keep, "\n\n")
}

// startFailureLogTailBytes is how much of cluster.log to inline into a start
// failure. Enough to carry a bind error, a config rejection or a panic header;
// small enough not to bury the assertion that reported it.
const startFailureLogTailBytes = 4096

// startFailureLogTail returns the tail of the cluster log, formatted for
// appending to a start-failure error.
//
// WHY the log is INLINED rather than merely referenced: the error used to name
// the cluster.log path and nothing else, and that path is inside a per-run
// temporary tree. The nightly's testport stage runs in a throwaway worktree
// under tmp/nightly-src-<run>/ which is deleted when the run finishes, so by
// the time anyone read the failure the file it pointed at no longer existed.
// TestPort_PgoutputInterop* failed with exactly this error on two consecutive
// nights (AI-20260921-000212-008..-017, AI-20260922-004850-006..-015) and
// neither night's root cause could be recovered, because the only evidence was
// behind a deleted path. It does not reproduce on demand, so the realistic way
// to learn the cause is to make the NEXT occurrence carry it.
//
// Best-effort by construction: a start failure is already the error being
// reported, so a failure to read the log must never replace it. Any problem
// here degrades to the bare path, which is what the caller had before.
func (c *Cluster) startFailureLogTail() string {
	if c.logPath == "" {
		return ""
	}
	data, err := os.ReadFile(c.logPath)
	if err != nil {
		return fmt.Sprintf("\n--- cluster.log unreadable: %v ---", err)
	}
	if len(data) == 0 {
		return "\n--- cluster.log is empty ---"
	}
	truncated := false
	if len(data) > startFailureLogTailBytes {
		data = data[len(data)-startFailureLogTailBytes:]
		truncated = true
	}
	hdr := "--- cluster.log tail ---"
	if truncated {
		hdr = fmt.Sprintf("--- cluster.log tail (last %d bytes) ---", startFailureLogTailBytes)
	}
	return fmt.Sprintf("\n%s\n%s\n--- end cluster.log ---", hdr, string(data))
}

// Stop runs `goopg stop -D ...` with the requested shutdown mode.
func (c *Cluster) Stop(mode ShutdownMode) error {
	if mode == "" {
		mode = ShutdownFast
	}
	// Use an adaptive timeout: the goopg stop command itself waits up to
	// shutdownWait seconds.
	res, err := c.runGoopgTimeout(c.shutdownWait+30*time.Second, "stop", "-D", c.dataDir, "-mode", string(mode), "-t", strconv.Itoa(int(c.shutdownWait.Seconds())))
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		c.mu.Lock()
		cmd, exited := c.cmd, c.exited
		c.mu.Unlock()
		return fmt.Errorf("stop failed: %s%s", strings.TrimSpace(res.Stderr), c.stuckStopStacks(cmd, exited))
	}
	c.mu.Lock()
	c.cmd = nil
	c.mu.Unlock()
	return nil
}

// stuckStopStacks makes a server that did not finish its shutdown say where
// it is stuck. A running goopg handles SIGQUIT itself (immediate shutdown),
// so it gets SIGABRT, on which the Go runtime writes every goroutine's stack
// to stderr — cluster.log — and exits. The stacks of goroutine 1 and of the
// goroutines in the checkpointer, the buffer pool, WAL or a shutdown path are
// inlined, because the log is deleted with the run.
//
// WHY: TestPort_AlterServerUpdatesCatalogRow's restart on the 2027-01-02
// nightly ended with "checkpoint starting: shutdown immediate" and no exit in
// 30 s; it did not reproduce in 23 runs, four at a time
// (AI-20270102-000001-001).
func (c *Cluster) stuckStopStacks(cmd *exec.Cmd, exited <-chan struct{}) string {
	if cmd == nil || cmd.Process == nil || c.logPath == "" {
		return ""
	}
	before := int64(0)
	if fi, err := os.Stat(c.logPath); err == nil {
		before = fi.Size()
	}
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		pgid = cmd.Process.Pid
	}
	if err := syscall.Kill(-pgid, syscall.SIGABRT); err != nil {
		return fmt.Sprintf("\n--- no goroutine dump: SIGABRT: %v ---", err)
	}
	if exited != nil {
		select {
		case <-exited:
		case <-time.After(stuckStartWait):
		}
	} else {
		time.Sleep(stuckStartWait)
	}
	c.mu.Lock()
	c.cmd = nil
	c.mu.Unlock()
	data, err := os.ReadFile(c.logPath)
	if err != nil || int64(len(data)) <= before {
		return "\n--- no goroutine dump in cluster.log after SIGABRT ---"
	}
	stacks := shutdownGoroutines(string(data[before:]))
	if stacks == "" {
		return "\n--- SIGABRT output holds no goroutine 1 or shutdown stack ---"
	}
	if len(stacks) > stuckStartStacksBytes {
		stacks = stacks[:stuckStartStacksBytes] + "\n…(truncated)"
	}
	return "\n--- stuck-stop goroutines (SIGABRT) ---\n" + stacks + "\n--- end goroutines ---"
}

// shutdownGoroutines selects, from a Go runtime goroutine dump, goroutine 1
// and every goroutine with a checkpointer, buffer-pool, WAL or shutdown
// frame.
func shutdownGoroutines(dump string) string {
	var keep []string
	for block := range strings.SplitSeq(dump, "\n\n") {
		block = strings.TrimSpace(block)
		if !strings.HasPrefix(block, "goroutine ") {
			continue
		}
		lower := strings.ToLower(block)
		if strings.HasPrefix(block, "goroutine 1 ") || strings.Contains(block, "/internal/storage.") ||
			strings.Contains(block, "/xlog.") || strings.Contains(lower, "shutdown") || strings.Contains(lower, "checkpoint") {
			keep = append(keep, block)
		}
	}
	return strings.Join(keep, "\n\n")
}

// Kill sends SIGKILL to the goopg server process unconditionally
// (simulates an OOM kill or `kill -9`). Use for crash-recovery tests.
// The process is gone immediately; data directory is left as-is for
// WAL replay on the next Start().
func (c *Cluster) Kill() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd == nil || c.cmd.Process == nil {
		return errors.New("cluster not running")
	}
	// M0106-0010 batched-55: SIGKILL the entire process group so the
	// actual goopg server (spawned as a child of the `go run` wrapper)
	// dies too. `cmd.Process.Kill()` only signals the wrapper PID; the
	// orphaned server keeps listening on the goopg port and accepts
	// connections (including post-failover INSERTs that should go to the
	// promoted PG standby). Start() puts the wrapper in its own process
	// group via Setpgid so negative-PID-to-pgrp signalling is safe.
	pgid, err := syscall.Getpgid(c.cmd.Process.Pid)
	if err != nil {
		// Fallback: kill only the wrapper if pgid is unobtainable
		// (the process may already be gone).
		pgid = c.cmd.Process.Pid
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		// ESRCH means the process group is already gone (crashed). Clear the
		// cmd handle so Start() can restart the server for recovery flows.
		if errors.Is(err, syscall.ESRCH) {
			c.cmd = nil
			return nil
		}
		return fmt.Errorf("kill pgrp -%d: %w", pgid, err)
	}
	// Until the killed server is gone its PID holds postmaster.pid, and a
	// Start right after would be refused. exited waits for the whole group.
	if c.exited != nil {
		select {
		case <-c.exited:
		case <-time.After(30 * time.Second):
			return fmt.Errorf("process group %d is still there 30 s after SIGKILL", pgid)
		}
	}
	c.cmd = nil
	return nil
}

// pmStatus is pg_ctl start -w's view of postmaster.pid's status line: the
// server's PMSTATUS reply ("starting" while a hot standby has not reached
// consistency). Anything unreadable counts as "ready", so a server without
// the command behaves as before.
func (c *Cluster) pmStatus() string {
	pf, err := control.ParsePIDFile(c.dataDir)
	if err != nil {
		return "ready"
	}
	reply, err := control.Send(pf.SocketPath, "PMSTATUS", 2*time.Second)
	if err != nil || strings.HasPrefix(reply, "ERR") {
		return "ready"
	}
	return reply
}

// WaitExit waits up to timeout for the last started server process to exit
// on its own — a server that stops itself with a FATAL removes
// postmaster.pid before its process is gone — and reports whether it did.
// It is true at once when no server was ever started.
func (c *Cluster) WaitExit(timeout time.Duration) bool {
	c.mu.Lock()
	exited := c.exited
	c.mu.Unlock()
	if exited == nil {
		return true
	}
	select {
	case <-exited:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Restart performs stop+start.
func (c *Cluster) Restart(mode ShutdownMode) error {
	if err := c.Stop(mode); err != nil {
		return err
	}
	return c.Start()
}

// Reload runs `goopg reload -D <dir>`.
func (c *Cluster) Reload() error {
	res, err := c.runGoopg("reload", "-D", c.dataDir)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("reload failed: %s", strings.TrimSpace(res.Stderr))
	}
	return nil
}

// Checkpoint runs `goopg checkpoint -D <dir>`.
func (c *Cluster) Checkpoint() error {
	res, err := c.runGoopg("checkpoint", "-D", c.dataDir)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("checkpoint failed: %s", strings.TrimSpace(res.Stderr))
	}
	return nil
}

// Status runs `goopg status -D <dir>` and returns (exitCode, combinedOutput).
func (c *Cluster) Status() (int, string, error) {
	res, err := c.runGoopg("status", "-D", c.dataDir)
	if err != nil {
		return 1, "", err
	}
	code := res.ExitCode
	stderr := strings.TrimSpace(res.Stderr)
	if code == 1 {
		if mapped, ok := parseGoRunWrappedExitStatus(stderr); ok {
			code = mapped
			stderr = stripGoRunWrappedExitStatus(stderr)
		}
	}
	msg := strings.TrimSpace(strings.TrimSpace(res.Stdout + "\n" + stderr))
	return code, msg, nil
}

// WaitForStatus polls status until exit code matches want.
func (c *Cluster) WaitForStatus(want int, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		code, msg, err := c.Status()
		if err == nil && code == want {
			return nil
		}
		_ = msg
		time.Sleep(50 * time.Millisecond)
	}
	code, msg, err := c.Status()
	if err != nil {
		return fmt.Errorf("wait for status=%d: %w", want, err)
	}
	return fmt.Errorf("wait for status=%d: got status=%d (%s)", want, code, msg)
}

// libpqEnv returns the LD_LIBRARY_PATH override needed for the in-tree
// psql/pgbench binaries (postgres/local_install/bin) to resolve symbols
// against their own bundled libpq rather than an incompatible system
// libpq.so first on the dynamic linker's search path (e.g. a pre-pipeline-
// mode libpq missing PQsendPipelineSync, which fails with a "symbol lookup
// error" the first time it's lazily bound rather than at process start).
func (c *Cluster) libpqEnv() string {
	return "LD_LIBRARY_PATH=" + filepath.Join(c.repoRoot, "postgres", "local_install", "lib")
}

// PSQL runs a foreground psql command against this cluster.
func (c *Cluster) PSQL(args ...string) (util.CommandResult, error) {
	return c.PSQLTimeout(30*time.Second, args...)
}

// PSQLTimeout is PSQL with a caller-chosen time limit — the TAP harness
// passes PostgreSQL::Test::Utils' $timeout_default (180 s), which upstream's
// psql calls run under.
func (c *Cluster) PSQLTimeout(timeout time.Duration, args ...string) (util.CommandResult, error) {
	host, port, err := splitHostPort(c.listenAddr)
	if err != nil {
		return util.CommandResult{}, err
	}
	base := []string{"-h", host, "-p", port, "-U", c.user, "-d", c.database}
	base = append(base, args...)
	return util.RunCommand(util.CommandSpec{
		Name:    c.psqlPath,
		Args:    base,
		Dir:     c.repoRoot,
		Env:     []string{"PGPASSWORD=", c.libpqEnv()},
		Timeout: timeout,
	})
}

// PSQLWithPassword runs psql like PSQL, but with a caller-supplied
// PGPASSWORD instead of the default empty one — for exercising
// password-based auth methods (SCRAM/MD5) end-to-end against a real libpq
// client rather than lib/pq's Go reimplementation.
func (c *Cluster) PSQLWithPassword(password string, args ...string) (util.CommandResult, error) {
	host, port, err := splitHostPort(c.listenAddr)
	if err != nil {
		return util.CommandResult{}, err
	}
	base := []string{"-h", host, "-p", port, "-U", c.user, "-d", c.database}
	base = append(base, args...)
	return util.RunCommand(util.CommandSpec{
		Name:    c.psqlPath,
		Args:    base,
		Dir:     c.repoRoot,
		Env:     []string{"PGPASSWORD=" + password, c.libpqEnv()},
		Timeout: 30 * time.Second,
	})
}

// PGbench runs a foreground pgbench command against this cluster.
func (c *Cluster) PGbench(args ...string) (util.CommandResult, error) {
	host, port, err := splitHostPort(c.listenAddr)
	if err != nil {
		return util.CommandResult{}, err
	}
	base := []string{"-h", host, "-p", port, "-U", c.user, c.database}
	base = append(base, args...)
	return util.RunCommand(util.CommandSpec{
		Name:    c.pgbenchPath,
		Args:    base,
		Dir:     c.repoRoot,
		Env:     []string{"PGPASSWORD=", c.libpqEnv()},
		Timeout: 120 * time.Second,
	})
}

// StartPSQL starts a background psql process for long-running scripts.
func (c *Cluster) StartPSQL(args []string, stdin string) (*BackgroundPSQL, error) {
	host, port, err := splitHostPort(c.listenAddr)
	if err != nil {
		return nil, err
	}
	base := []string{"-h", host, "-p", port, "-U", c.user, "-d", c.database}
	base = append(base, args...)
	cmd := exec.Command(c.psqlPath, base...)
	cmd.Dir = c.repoRoot
	cmd.Env = append(os.Environ(), "PGPASSWORD=", c.libpqEnv())
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &BackgroundPSQL{cmd: cmd}, nil
}

func (s *BackgroundPSQL) Wait() error {
	if s == nil || s.cmd == nil {
		return nil
	}
	return s.cmd.Wait()
}

func (s *BackgroundPSQL) Stop() error {
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		return nil
	}
	return s.cmd.Process.Kill()
}

// Query executes SQL using Go's lib/pq database/sql client and returns rows as
// text values.
func (c *Cluster) Query(ctx context.Context, sqlText string) ([][]string, error) {
	return c.QueryWithOptions(ctx, "", sqlText)
}

// QueryWithOptions is Query on a connection whose startup packet carries
// `options` (PGOPTIONS syntax, e.g. "-c enable_hashjoin=off"), so a
// session GUC applies to the statement even though every call opens a fresh
// connection. The server runs in a separate process, so this — not a planner
// package setter in the test process — is how a test reaches its settings.
func (c *Cluster) QueryWithOptions(ctx context.Context, options, sqlText string) ([][]string, error) {
	host, port, err := splitHostPort(c.listenAddr)
	if err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("host=%s port=%s user=%s dbname=%s sslmode=disable", host, port, c.user, c.database)
	if options != "" {
		dsn += " options='" + strings.ReplaceAll(options, "'", `\'`) + "'"
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make([][]string, 0)
	for rows.Next() {
		raw := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		line := make([]string, len(cols))
		for i := range raw {
			if raw[i].Valid {
				line[i] = raw[i].String
			}
		}
		out = append(out, line)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// RunClientTool runs a PostgreSQL client tool (createdb, dropdb, vacuumdb,
// reindexdb, clusterdb, createuser, dropuser, pg_isready, etc.) with
// -h/-p/-U connection flags pre-filled from this cluster's listen address
// and user.  The named binary must be on PATH.
func (c *Cluster) RunClientTool(name string, args ...string) (util.CommandResult, error) {
	if _, err := exec.LookPath(name); err != nil {
		return util.CommandResult{ExitCode: -1}, fmt.Errorf("%s not found in PATH: %w", name, err)
	}
	host, port, err := splitHostPort(c.listenAddr)
	if err != nil {
		return util.CommandResult{}, err
	}
	base := []string{"-h", host, "-p", port, "-U", c.user}
	base = append(base, args...)
	return util.RunCommand(util.CommandSpec{
		Name:    name,
		Args:    base,
		Dir:     c.repoRoot,
		// PGDATABASE as PostgreSQL::Test::Cluster sets it: a tool run without
		// a database (clusterdb, reindexdb) falls back to PGDATABASE, then
		// PGUSER, then the OS user name — never to -U.
		Env:     []string{"PGPASSWORD=", "PGDATABASE=postgres"},
		Timeout: 60 * time.Second,
	})
}

// AppendPostgresqlConf appends one line to postgresql.conf.
func (c *Cluster) AppendPostgresqlConf(line string) error {
	return appendLine(filepath.Join(c.dataDir, "postgresql.conf"), line)
}

// AppendPGHBA appends one line to pg_hba.conf.
func (c *Cluster) AppendPGHBA(line string) error {
	return appendLine(filepath.Join(c.dataDir, "pg_hba.conf"), line)
}

// WritePGAuth writes (or replaces) <datadir>/pg_auth with lines of the
// form "username:secret". The server auto-loads this file on startup
// to populate its in-memory UserStore for password/SCRAM auth.
func (c *Cluster) WritePGAuth(entries map[string]string) error {
	var sb strings.Builder
	sb.WriteString("# pg_auth: username:secret (plaintext, md5<hex>, or SCRAM verifier)\n")
	for user, secret := range entries {
		sb.WriteString(user)
		sb.WriteByte(':')
		sb.WriteString(secret)
		sb.WriteByte('\n')
	}
	return os.WriteFile(filepath.Join(c.dataDir, "pg_auth"), []byte(sb.String()), 0o600)
}

// WaitForLogContains waits until cluster log output contains needle.
func (c *Cluster) WaitForLogContains(needle string, timeout time.Duration) error {
	return util.WaitForFileContains(c.logPath, needle, timeout)
}

// TruncateLog emulates pg_ctl logrotate for a single-file log target.
func (c *Cluster) TruncateLog() error {
	return os.WriteFile(c.logPath, nil, 0o644)
}

// initTimeout is long because init waits for a busy disk; tests run beside each other.
const initTimeout = 3 * time.Minute

// command returns the program that runs goopg, with its leading arguments.
func (c *Cluster) command() ([]string, error) {
	if len(c.goopgCommand) > 0 {
		return c.goopgCommand, nil
	}
	bin, err := serverbin.Path(c.repoRoot)
	if err != nil {
		return nil, err
	}
	return []string{bin}, nil
}

func (c *Cluster) runGoopg(args ...string) (util.CommandResult, error) {
	return c.runGoopgTimeout(30*time.Second, args...)
}

func (c *Cluster) runGoopgTimeout(timeout time.Duration, args ...string) (util.CommandResult, error) {
	goopg, err := c.command()
	if err != nil {
		return util.CommandResult{ExitCode: -1}, err
	}
	cmdArgs := append(append([]string{}, goopg[1:]...), args...)
	return util.RunCommand(util.CommandSpec{
		Name:    goopg[0],
		Args:    cmdArgs,
		Dir:     c.repoRoot,
		Timeout: timeout,
	})
}

func splitHostPort(addr string) (string, string, error) {
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", err
	}
	return h, p, nil
}

func appendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	_, err = f.WriteString(line)
	return err
}

func parseGoRunWrappedExitStatus(stderr string) (int, bool) {
	line := strings.TrimSpace(stderr)
	if !strings.HasPrefix(line, "exit status ") {
		return 0, false
	}
	v := strings.TrimSpace(strings.TrimPrefix(line, "exit status "))
	code, err := strconv.Atoi(v)
	if err != nil {
		return 0, false
	}
	return code, true
}

func stripGoRunWrappedExitStatus(stderr string) string {
	line := strings.TrimSpace(stderr)
	if strings.HasPrefix(line, "exit status ") {
		return ""
	}
	return stderr
}
