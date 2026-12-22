package testport

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ExtensionCFunctionPGProcRow pins M0149-0029e: CREATE EXTENSION
// pg_prewarm writes the script's C function as a real pg_proc row — PG layout,
// probin '$libdir/pg_prewarm', the four argument defaults as a pg_node_tree
// List — so a PostgreSQL 18.3 node reading the cluster resolves
// pg_prewarm(oid). goopg itself must still start with that row in its heap
// (its routine reload skips extension C functions), and DROP EXTENSION must
// remove it. The final check cold-starts PG 18.3 (the test-module toolchain,
// which has pg_prewarm.so) on goopg's data directory.
func TestPort_ExtensionCFunctionPGProcRow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	modules := tapnode.ModulesBinDir(t, repo)

	n := tapnode.NewGoopg(t, repo, "main")
	n.AppendConf("full_page_writes = off")
	n.Start()
	n.SafePSQL("postgres", "CREATE EXTENSION pg_prewarm")
	n.Restart()
	if got := n.SafePSQL("postgres", "SELECT pg_prewarm('pg_class') > 0"); got != "t" {
		t.Fatalf("goopg pg_prewarm after restart: %q", got)
	}
	// DROP removes the member row; a second CREATE writes a fresh one, so a
	// PG reader must find exactly one pg_prewarm.
	n.SafePSQL("postgres", "DROP EXTENSION pg_prewarm")
	n.Restart()
	n.SafePSQL("postgres", "CREATE EXTENSION pg_prewarm")
	n.Restart()
	n.Stop(tapnode.StopFast)

	// Cold-start PG 18.3 on a copy of goopg's data directory.
	pgdata := filepath.Join(t.TempDir(), "pgdata")
	if out, err := exec.Command("cp", "-a", n.DataDir(), pgdata).CombinedOutput(); err != nil {
		t.Fatalf("copy data dir: %v\n%s", err, out)
	}
	_ = os.Chmod(pgdata, 0o700)
	_ = os.Remove(filepath.Join(pgdata, "postmaster.pid"))
	_, port, _ := net.SplitHostPort(reserveLoopbackPort(t))
	logf := filepath.Join(t.TempDir(), "pg.log")
	ctl := filepath.Join(modules, "pg_ctl")
	if out, err := exec.Command(ctl, "start", "-D", pgdata, "-l", logf, "-w", "-o",
		fmt.Sprintf("-p %s -c listen_addresses=127.0.0.1 -k %s", port, t.TempDir())).CombinedOutput(); err != nil {
		lg, _ := os.ReadFile(logf)
		t.Fatalf("pg_ctl start: %v\n%s\n%s", err, out, lg)
	}
	t.Cleanup(func() { _ = exec.Command(ctl, "-D", pgdata, "-m", "immediate", "stop").Run() })
	psql := func(q string) string {
		t.Helper()
		out, err := exec.Command(filepath.Join(modules, "psql"), "-h", "127.0.0.1", "-p", port,
			"-U", "postgres", "-d", "postgres", "-XAtq", "-v", "ON_ERROR_STOP=1", "-c", q).CombinedOutput()
		if err != nil {
			t.Fatalf("PG psql %q: %v\n%s", q, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := psql("SELECT count(*), min(pronargdefaults), min(probin), min(prosrc) FROM pg_proc WHERE proname = 'pg_prewarm'"); got != "1|4|$libdir/pg_prewarm|pg_prewarm" {
		t.Fatalf("PG reads pg_proc row %q, want 1|4|$libdir/pg_prewarm|pg_prewarm", got)
	}
	if got := psql("SELECT pg_get_function_arguments('pg_prewarm'::regproc)"); got !=
		"regclass, mode text DEFAULT 'buffer'::text, fork text DEFAULT 'main'::text, first_block bigint DEFAULT NULL::bigint, last_block bigint DEFAULT NULL::bigint" {
		t.Fatalf("PG pg_get_function_arguments = %q", got)
	}
	if got := psql("SELECT pg_prewarm(1259::oid) > 0"); got != "t" {
		t.Fatalf("PG pg_prewarm(oid) = %q", got)
	}
	if got := psql("SELECT count(*) FROM pg_depend WHERE classid = 'pg_proc'::regclass AND refclassid = 'pg_extension'::regclass AND deptype = 'e' AND objid = 'pg_prewarm'::regproc"); got != "1" {
		t.Fatalf("PG pg_depend extension-membership rows = %q, want 1", got)
	}
}
