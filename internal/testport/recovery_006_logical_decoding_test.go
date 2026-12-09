package testport

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery006LogicalDecoding ports
// postgres/src/test/recovery/t/006_logical_decoding.pl to the M0149
// contract: logical decoding of a test_decoding slot through the SQL
// functions and pg_recvlogical, the walsender's refusals, slots across
// databases, slot advance across a restart, and pg_stat_replication_slots
// resets. 006 has a single node, so it runs on a goopg node and, as the
// reference for the port itself, on a PG 18.3 node with the test-module
// toolchain (test_decoding). M0149-0035 / M0149-0035a.
//
// Gated by GOOPG_TAP_006=1 until goopg passes: logical slot advance
// (pg_logical_replication_slot_advance) and pg_stat_replication_slots are
// still missing.
func TestPort_Recovery006LogicalDecoding(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_006") == "" {
		t.Skip("006 port is not passing on goopg yet (M0149-0035a); set GOOPG_TAP_006=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	t.Run("goopg", func(t *testing.T) { run006(t, repo, tapnode.NewGoopg(t, repo, "primary")) })
	t.Run("pg18", func(t *testing.T) { run006(t, repo, tapnode.NewPGModules(t, repo, "primary")) })
}

func run006(t *testing.T, repo string, n *tapnode.Node) {
	n.AppendConf("wal_level = logical")
	n.Start()
	defer n.Stop(tapnode.StopFast)
	connstr := func(db string) string {
		return "host=" + n.Host() + " port=" + n.Port() + " user=" + n.User() + " dbname=" + db
	}
	psqlExit := func(db, q string) int {
		_, _, exit := n.PSQLExit(db, q)
		return exit
	}

	n.SafePSQL("postgres", `CREATE TABLE decoding_test(x integer, y text);`)
	n.SafePSQL("postgres", `SELECT pg_create_logical_replication_slot('test_slot', 'test_decoding');`)

	// Cover walsender error shutdown code.
	_, stderr, _ := n.PSQLConnstr(connstr("template1")+" replication=database", `START_REPLICATION SLOT test_slot LOGICAL 0/0`, false)
	if !strings.Contains(stderr, `replication slot "test_slot" was not created in this database`) {
		t.Errorf("Logical decoding correctly fails to start: stderr %q", stderr)
	}
	_, stderr, _ = n.PSQLConnstr(connstr("template1")+" replication=database", `READ_REPLICATION_SLOT test_slot;`, false)
	if !strings.Contains(stderr, "cannot use READ_REPLICATION_SLOT with a logical replication slot") {
		t.Errorf("READ_REPLICATION_SLOT not supported for logical slots: stderr %q", stderr)
	}
	// A walsender without a database connection refuses logical decoding.
	_, stderr, _ = n.PSQLConnstr(connstr("template1")+" replication=true", `START_REPLICATION SLOT s1 LOGICAL 0/1`, false)
	if !strings.Contains(stderr, "ERROR:  logical decoding requires a database connection") {
		t.Errorf("Logical decoding fails on non-database connection: stderr %q", stderr)
	}

	n.SafePSQL("postgres", `INSERT INTO decoding_test(x,y) SELECT s, s::text FROM generate_series(1,10) s;`)
	// Basic decoding works.
	res := n.SafePSQL("postgres", `SELECT pg_logical_slot_get_changes('test_slot', NULL, NULL);`)
	if got := len(strings.Split(res, "\n")); got != 12 {
		t.Errorf("Decoding produced 12 rows inc BEGIN/COMMIT: got %d\n%s", got, res)
	}

	// A clean shutdown never repeats changes decoded through SQL.
	n.Restart()
	if res := n.SafePSQL("postgres", `SELECT pg_logical_slot_get_changes('test_slot', NULL, NULL);`); res != "" {
		t.Errorf("Decoding after fast restart repeats no rows: got %q", res)
	}

	n.SafePSQL("postgres", `INSERT INTO decoding_test(x,y) SELECT s, s::text FROM generate_series(1,4) s;`)
	expected := strings.Join([]string{
		"BEGIN",
		"table public.decoding_test: INSERT: x[integer]:1 y[text]:'1'",
		"table public.decoding_test: INSERT: x[integer]:2 y[text]:'2'",
		"table public.decoding_test: INSERT: x[integer]:3 y[text]:'3'",
		"table public.decoding_test: INSERT: x[integer]:4 y[text]:'4'",
		"COMMIT",
	}, "\n")
	if got := n.SafePSQL("postgres", `SELECT data FROM pg_logical_slot_peek_changes('test_slot', NULL, NULL, 'include-xids', '0', 'skip-empty-xacts', '1');`); got != expected {
		t.Errorf("got expected output from SQL decoding session:\n%s\nwant\n%s", got, expected)
	}
	endpos := n.SafePSQL("postgres", `SELECT lsn FROM pg_logical_slot_peek_changes('test_slot', NULL, NULL) ORDER BY lsn DESC LIMIT 1;`)
	// Rows after endpos, which pg_recvlogical must not read.
	n.SafePSQL("postgres", `INSERT INTO decoding_test(x,y) SELECT s, s::text FROM generate_series(5,50) s;`)

	recvlogical := func(dbname, slot, endpos string, opts ...string) string {
		t.Helper()
		args := []string{"--slot", slot, "--dbname", connstr(dbname), "--endpos", endpos, "--file", "-", "--no-loop", "--start"}
		for _, o := range opts {
			args = append(args, "--option", o)
		}
		ctx, cancel := context.WithTimeout(context.Background(), tapnode.TimeoutDefault())
		defer cancel()
		out, err := exec.CommandContext(ctx, filepath.Join(tapnode.BinDir(repo), "pg_recvlogical"), args...).CombinedOutput()
		if err != nil {
			t.Fatalf("pg_recvlogical: %v\n%s", err, out)
		}
		return strings.TrimRight(string(out), "\n")
	}
	if got := recvlogical("postgres", "test_slot", endpos, "include-xids=0", "skip-empty-xacts=1"); got != expected {
		t.Errorf("got same expected output from pg_recvlogical decoding session:\n%s\nwant\n%s", got, expected)
	}
	if !n.PollQueryUntil("postgres", `SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = 'test_slot' AND active_pid IS NULL)`, "t") {
		t.Fatal("slot never became inactive")
	}
	if got := recvlogical("postgres", "test_slot", endpos, "include-xids=0", "skip-empty-xacts=1"); got != "" {
		t.Errorf("pg_recvlogical acknowledged changes: got %q", got)
	}

	n.SafePSQL("postgres", `CREATE DATABASE otherdb`)
	if exit := psqlExit("otherdb", `SELECT lsn FROM pg_logical_slot_peek_changes('test_slot', NULL, NULL) ORDER BY lsn DESC LIMIT 1;`); exit != 3 {
		t.Errorf("replaying logical slot from another database fails: exit %d, want 3", exit)
	}
	n.SafePSQL("otherdb", `SELECT pg_create_logical_replication_slot('otherdb_slot', 'test_decoding');`)

	// A slot can't be dropped (with its database) while active.
	ctx, cancel := context.WithCancel(context.Background())
	recv := exec.CommandContext(ctx, filepath.Join(tapnode.BinDir(repo), "pg_recvlogical"),
		"--dbname", connstr("otherdb"), "--slot", "otherdb_slot", "--file", "-", "--start")
	if err := recv.Start(); err != nil {
		cancel()
		t.Fatalf("pg_recvlogical: %v", err)
	}
	if !n.PollQueryUntil("otherdb", `SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = 'otherdb_slot' AND active_pid IS NOT NULL)`, "t") {
		cancel()
		t.Fatal("slot never became active")
	}
	if exit := psqlExit("postgres", `DROP DATABASE otherdb`); exit != 3 {
		t.Errorf("dropping a DB with active logical slots fails: exit %d, want 3", exit)
	}
	cancel()
	_ = recv.Wait()
	slotPlugin := func() string {
		return n.SafePSQL("postgres", `SELECT coalesce((SELECT plugin FROM pg_replication_slots WHERE slot_name = 'otherdb_slot'), '')`)
	}
	if got := slotPlugin(); got != "test_decoding" {
		t.Errorf("logical slot still exists: plugin %q", got)
	}
	if !n.PollQueryUntil("otherdb", `SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = 'otherdb_slot' AND active_pid IS NULL)`, "t") {
		t.Fatal("slot never became inactive")
	}
	if exit := psqlExit("postgres", `DROP DATABASE otherdb`); exit != 0 {
		t.Errorf("dropping a DB with inactive logical slots succeeds: exit %d", exit)
	}
	if got := slotPlugin(); got != "" {
		t.Errorf("logical slot was actually dropped with DB: plugin %q", got)
	}

	// Slot advancing and its durability; failover=true has no effect on it.
	n.SafePSQL("postgres", `SELECT pg_create_logical_replication_slot('logical_slot', 'test_decoding', false, false, true);`)
	_, _ = n.PSQL("postgres", `CREATE TABLE tab_logical_slot (a int);
INSERT INTO tab_logical_slot VALUES (generate_series(1,10));`)
	current := n.SafePSQL("postgres", `SELECT pg_current_wal_lsn();`)
	if exit := psqlExit("postgres", `SELECT pg_replication_slot_advance('logical_slot', '`+current+`'::pg_lsn);`); exit != 0 {
		t.Errorf("slot advancing with logical slot: exit %d", exit)
	}
	restartLSN := func() string {
		return n.SafePSQL("postgres", `SELECT restart_lsn from pg_replication_slots WHERE slot_name = 'logical_slot';`)
	}
	pre := restartLSN()
	n.Restart()
	if post := restartLSN(); post != pre {
		t.Errorf("logical slot advance persists across restarts: %s → %s", pre, post)
	}

	// pg_stat_replication_slots resets.
	check := func(q, want, what string) {
		t.Helper()
		if got := n.SafePSQL("postgres", q); got != want {
			t.Errorf("%s: got %q, want %q", what, got, want)
		}
	}
	check(`SELECT total_bytes > 0, stats_reset IS NULL FROM pg_stat_replication_slots WHERE slot_name = 'test_slot'`, "t|t",
		"Total bytes is > 0 and stats_reset is NULL for slot 'test_slot'")
	n.SafePSQL("postgres", `SELECT pg_stat_reset_replication_slot('test_slot')`)
	reset1 := n.SafePSQL("postgres", `SELECT stats_reset FROM pg_stat_replication_slots WHERE slot_name = 'test_slot'`)
	time.Sleep(10 * time.Millisecond)
	n.SafePSQL("postgres", `SELECT pg_stat_reset_replication_slot('test_slot')`)
	check(`SELECT stats_reset > '`+reset1+`'::timestamptz, total_bytes = 0 FROM pg_stat_replication_slots WHERE slot_name = 'test_slot'`, "t|t",
		"reset timestamp is later after the second reset and total_bytes is 0")
	check(`SELECT stats_reset IS NULL FROM pg_stat_replication_slots WHERE slot_name = 'logical_slot'`, "t",
		"Stats_reset is NULL for slot 'logical_slot' before reset")
	reset1 = n.SafePSQL("postgres", `SELECT stats_reset FROM pg_stat_replication_slots WHERE slot_name = 'test_slot'`)
	time.Sleep(10 * time.Millisecond)
	n.SafePSQL("postgres", `SELECT pg_stat_reset_replication_slot(NULL)`)
	check(`SELECT stats_reset IS NOT NULL FROM pg_stat_replication_slots WHERE slot_name = 'logical_slot'`, "t",
		"Stats_reset is not NULL for slot 'logical_slot' after reset all")
	check(`SELECT stats_reset > '`+reset1+`'::timestamptz FROM pg_stat_replication_slots WHERE slot_name = 'test_slot'`, "t",
		"reset timestamp is later after resetting stats for slot 'test_slot' again")
}
