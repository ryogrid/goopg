package testport

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgRecvlogical030Assertions is the number of assertions
// postgres/src/bin/pg_basebackup/t/030_pg_recvlogical.pl makes: 9 from
// program_help_ok (4), program_version_ok (3) and
// program_options_handling_ok (2), then 15 in the body — 5 command_fails,
// 7 command_ok, 2 isnt and 1 is.
const pgRecvlogical030Assertions = 24

// TestPort_PgRecvlogical030 ports
// postgres/src/bin/pg_basebackup/t/030_pg_recvlogical.pl step by step
// (M0095-0004a): the real pg_recvlogical binary against a running goopg
// node configured as the .pl configures it (allows_streaming, has_archiving,
// wal_level logical, max_prepared_transactions 10). Every upstream assertion
// is made, in order: the program_* checks, the four usage failures, slot
// creation with a restart_lsn, decoding a transaction with --start --endpos,
// --drop-slot, a two-phase slot that decodes a PREPARE / COMMIT PREPARED pair
// (and refuses --enable-two-phase together with --start), --drop-slot
// without a dbname, and --enable-failover reported by pg_replication_slots.
// Assertions are counted ("tap 030: a/n") and do not stop the run, as in the
// .pl. It replaced a port of the same name that ran only the usage checks,
// without a server, and then skipped.
func TestPort_PgRecvlogical030(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := filepath.Join(tapnode.BinDir(repo), "pg_recvlogical")

	passed, seen := 0, 0
	defer func() {
		t.Logf("tap 030 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, pgRecvlogical030Assertions, seen)
		if !t.Failed() && seen != pgRecvlogical030Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, pgRecvlogical030Assertions)
		}
	}()
	ok := func(cond bool, name string, detail ...string) {
		t.Helper()
		seen++
		if cond {
			passed++
			return
		}
		t.Errorf("not ok: %s %s", name, strings.Join(detail, " "))
	}
	// env is what the TAP framework exports for the node it started
	// (PGHOST, PGPORT): a command without --dbname — "drop could work
	// without dbname" — reaches the node through it.
	var env []string
	run := func(args ...string) (stdout, stderr string, success bool) {
		t.Helper()
		var o, e bytes.Buffer
		cmd := exec.Command(bin, args...)
		if env != nil {
			cmd.Env = append(os.Environ(), env...)
		}
		cmd.Stdout, cmd.Stderr = &o, &e
		err := cmd.Run()
		return o.String(), e.String(), err == nil
	}

	// program_help_ok / program_version_ok / program_options_handling_ok.
	out, errOut, success := run("--help")
	ok(success, "pg_recvlogical --help exit code 0", errOut)
	ok(out != "", "pg_recvlogical --help goes to stdout")
	ok(errOut == "", "pg_recvlogical --help nothing to stderr", errOut)
	var long []string
	for _, l := range strings.Split(out, "\n") {
		if len(l) > 95 {
			long = append(long, l)
		}
	}
	ok(len(long) == 0, "pg_recvlogical --help maximum line length", strings.Join(long, "\n"))
	out, errOut, success = run("--version")
	ok(success, "pg_recvlogical --version exit code 0", errOut)
	ok(out != "", "pg_recvlogical --version goes to stdout")
	ok(errOut == "", "pg_recvlogical --version nothing to stderr", errOut)
	_, errOut, success = run("--not-a-valid-option")
	ok(!success, "pg_recvlogical with invalid option nonzero exit code")
	ok(errOut != "", "pg_recvlogical with invalid option prints error message")

	node := tapnode.NewGoopg(t, repo, "main")
	// init(allows_streaming => 1, has_archiving => 1), then the .pl's conf.
	for _, l := range []string{
		"wal_level = replica", "max_wal_senders = 10", "max_replication_slots = 10",
		"wal_log_hints = on", "hot_standby = on", "max_connections = 10",
	} {
		node.AppendConf(l)
	}
	node.EnableArchiving()
	for _, l := range []string{
		"wal_level = 'logical'", "max_replication_slots = 4", "max_wal_senders = 4",
		"log_min_messages = 'debug1'", "log_error_verbosity = verbose",
		"max_prepared_transactions = 10",
	} {
		node.AppendConf(l)
	}
	node.Start()
	conn := node.ConnStr()
	env = []string{"PGHOST=" + node.Host(), "PGPORT=" + node.Port(), "PGDATABASE=", "PGUSER=postgres"}

	commandOK := func(name string, args ...string) {
		t.Helper()
		_, e, s := run(args...)
		ok(s, name, e)
	}
	commandFails := func(name string, args ...string) {
		t.Helper()
		_, _, s := run(args...)
		ok(!s, name)
	}
	slotRestartLSN := func() string {
		t.Helper()
		return node.SafePSQL("postgres", "SELECT restart_lsn FROM pg_catalog.pg_replication_slots WHERE slot_name = 'test'")
	}

	commandFails("pg_recvlogical needs a slot name")
	commandFails("pg_recvlogical needs a database", "--slot", "test")
	commandFails("pg_recvlogical needs an action", "--slot", "test", "--dbname", conn)
	commandFails("no destination file", "--slot", "test", "--dbname", conn, "--start")

	commandOK("slot created", "--slot", "test", "--dbname", conn, "--create-slot")
	ok(slotRestartLSN() != "", "restart lsn is defined for new slot")

	node.PSQLExit("postgres", "CREATE TABLE test_table(x integer)")
	node.PSQLExit("postgres", "INSERT INTO test_table(x) SELECT y FROM generate_series(1, 10) a(y);")
	nextLSN := strings.TrimSpace(node.SafePSQL("postgres", "SELECT pg_current_wal_insert_lsn()"))

	commandOK("replayed a transaction", "--slot", "test", "--dbname", conn,
		"--start", "--endpos", nextLSN, "--no-loop", "--file", "-")
	commandOK("slot dropped", "--slot", "test", "--dbname", conn, "--drop-slot")

	// test with two-phase option enabled
	commandOK("slot with two-phase created", "--slot", "test", "--dbname", conn, "--create-slot", "--two-phase")
	ok(slotRestartLSN() != "", "restart lsn is defined for new slot")

	node.SafePSQL("postgres", "BEGIN; INSERT INTO test_table values (11); PREPARE TRANSACTION 'test'")
	node.SafePSQL("postgres", "COMMIT PREPARED 'test'")
	nextLSN = strings.TrimSpace(node.SafePSQL("postgres", "SELECT pg_current_wal_insert_lsn()"))

	commandFails("incorrect usage", "--slot", "test", "--dbname", conn,
		"--start", "--endpos", nextLSN, "--enable-two-phase", "--no-loop", "--file", "-")
	commandOK("replayed a two-phase transaction", "--slot", "test", "--dbname", conn,
		"--start", "--endpos", nextLSN, "--no-loop", "--file", "-")
	commandOK("drop could work without dbname", "--slot", "test", "--drop-slot")

	// test with failover option enabled
	commandOK("slot with failover created", "--slot", "test", "--dbname", conn, "--create-slot", "--enable-failover")
	ok(node.SafePSQL("postgres", "SELECT failover FROM pg_catalog.pg_replication_slots WHERE slot_name = 'test'") == "t",
		"failover is enabled for the new slot")
}
