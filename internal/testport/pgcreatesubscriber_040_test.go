package testport

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgCreatesubscriber040Assertions is the number of assertions
// postgres/src/bin/pg_basebackup/t/040_pg_createsubscriber.pl makes: 9 from
// the program_* helpers, 8 usage failures, 2 createdb, 6 refused targets,
// then 19 around the dry runs and the conversion.
const pgCreatesubscriber040Assertions = 44

// TestPort_PgCreatesubscriber040Wire is the M0095-0004b re-port of
// postgres/src/bin/pg_basebackup/t/040_pg_createsubscriber.pl: a goopg
// primary, physical standbys made from its base backups, and the real
// pg_createsubscriber converting a goopg standby into a logical subscriber.
// pg_createsubscriber stops and starts its target through the pg_ctl beside
// it, sockets only, and changes its system identifier with pg_resetwal, so
// the tools run from a directory that holds real copies of them and a
// `postgres` that is goopg (M0095-0004b1/b2). Each node has its own short
// socket directory, Cluster.pm's $node->host. Every upstream assertion is
// made in order and counted ("tap 040: a/n"); a failed one does not stop the
// run, a timeout does.
//
// TestPort_PgCreatesubscriber040 stays the must-pass function until this
// one passes and replaces it (re-port rule). Set GOOPG_TAP_040=1 to run it.
func TestPort_PgCreatesubscriber040Wire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_040") == "" {
		t.Skip("M0095-0004b re-port in progress; set GOOPG_TAP_040=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	// Tool directory: real copies (pg_ctl and pg_createsubscriber resolve
	// their own symlinks before looking for siblings) and postgres -> goopg.
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "goopg"), "./cmd/goopg")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	if err := os.Symlink(filepath.Join(bin, "goopg"), filepath.Join(bin, "postgres")); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"pg_createsubscriber", "pg_ctl", "pg_resetwal", "createdb"} {
		data, err := os.ReadFile(filepath.Join(tapnode.BinDir(repo), tool))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, tool), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"))

	passed, seen := 0, 0
	defer func() {
		t.Logf("tap 040 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, pgCreatesubscriber040Assertions, seen)
		if !t.Failed() && seen != pgCreatesubscriber040Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, pgCreatesubscriber040Assertions)
		}
	}()
	ok := func(cond bool, name string, detail ...string) {
		t.Helper()
		seen++
		if cond {
			passed++
			return
		}
		t.Errorf("not ok %d: %s %s", seen, name, strings.Join(detail, " "))
	}
	is := func(got, want, name string) {
		t.Helper()
		ok(got == want, name, fmt.Sprintf("got %q, want %q", got, want))
	}
	run := func(args ...string) (stdout, stderr string, success bool) {
		t.Helper()
		var o, e bytes.Buffer
		cmd := exec.Command(filepath.Join(bin, args[0]), args[1:]...)
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = &o, &e
		// A server pg_ctl started from inside the tool inherits its
		// stdout/stderr; once the tool exits, stop waiting for those pipes.
		cmd.WaitDelay = 10 * time.Second
		err := cmd.Run()
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
		return o.String(), e.String(), err == nil
	}
	commandOK := func(name string, args ...string) {
		t.Helper()
		_, e, s := run(args...)
		ok(s, name, lastLines(e, 15))
	}
	commandFails := func(name string, args ...string) {
		t.Helper()
		_, e, s := run(args...)
		ok(!s, name, lastLines(e, 5))
	}
	commandFailsLike := func(re, name string, args ...string) {
		t.Helper()
		_, e, s := run(args...)
		ok(!s && regexp.MustCompile(re).MatchString(e), name, lastLines(e, 5))
	}

	// program_help_ok / program_version_ok / program_options_handling_ok
	out, errOut, success := run("pg_createsubscriber", "--help")
	ok(success, "pg_createsubscriber --help exit code 0", errOut)
	ok(out != "", "pg_createsubscriber --help goes to stdout")
	ok(errOut == "", "pg_createsubscriber --help nothing to stderr", errOut)
	long := 0
	for _, l := range strings.Split(out, "\n") {
		if len(l) > 95 {
			long++
		}
	}
	ok(long == 0, "pg_createsubscriber --help maximum line length")
	out, errOut, success = run("pg_createsubscriber", "--version")
	ok(success, "pg_createsubscriber --version exit code 0", errOut)
	ok(out != "", "pg_createsubscriber --version goes to stdout")
	ok(errOut == "", "pg_createsubscriber --version nothing to stderr", errOut)
	_, errOut, success = run("pg_createsubscriber", "--not-a-valid-option")
	ok(!success, "pg_createsubscriber with invalid option nonzero exit code")
	ok(errOut != "", "pg_createsubscriber with invalid option prints error message")

	datadir := t.TempDir()
	commandFails("no subscriber data directory specified", "pg_createsubscriber")
	commandFails("no publisher connection string specified", "pg_createsubscriber", "--pgdata", datadir)
	base := []string{"pg_createsubscriber", "--verbose", "--pgdata", datadir, "--publisher-server", "port=5432"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }
	commandFails("no database name specified", with()...)
	commandFails("duplicate database name", with("--database", "pg1", "--database", "pg1")...)
	commandFails("duplicate publication name", with("--publication", "foo1", "--publication", "foo1", "--database", "pg1", "--database", "pg2")...)
	commandFails("wrong number of publication names", with("--publication", "foo1", "--database", "pg1", "--database", "pg2")...)
	commandFails("wrong number of subscription names", with("--publication", "foo1", "--publication", "foo2", "--subscription", "bar1", "--database", "pg1", "--database", "pg2")...)
	commandFails("wrong number of replication slot names", with("--publication", "foo1", "--publication", "foo2", "--subscription", "bar1", "--subscription", "bar2", "--replication-slot", "baz1", "--database", "pg1", "--database", "pg2")...)

	// Nodes. socketDir gives each its own short Unix-socket directory.
	socketDir := func(n *tapnode.Node) string {
		d, err := os.MkdirTemp("", "g040")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		n.AppendConf("unix_socket_directories = '" + d + "'")
		return d
	}
	logical := []string{"wal_level = logical", "max_wal_senders = 10", "max_replication_slots = 10", "hot_standby = on", "max_connections = 10"}
	nodeP := tapnode.NewGoopg(t, repo, "node_p")
	for _, l := range logical {
		nodeP.AppendConf(l)
	}
	nodeP.AppendConf("autovacuum = off")
	socketDir(nodeP)
	nodeP.Start()
	nodeF := tapnode.NewGoopg(t, repo, "node_f")
	for _, l := range logical {
		nodeF.AppendConf(l)
	}
	hostF := socketDir(nodeF)

	connstr := func(n *tapnode.Node, db string) string {
		db = strings.ReplaceAll(db, `\`, `\\`)
		db = strings.ReplaceAll(db, `'`, `\'`)
		return fmt.Sprintf("port=%s host=%s dbname='%s'", n.Port(), n.Host(), db)
	}
	generateDB := func(prefix string, from, to int, suffix string) string {
		name := prefix
		for i := from; i <= to; i++ {
			if i == 7 || i == 10 || i == 13 {
				continue
			}
			name += string(rune(i))
		}
		name += suffix
		commandOK(fmt.Sprintf("created database with ASCII characters from %d to %d", from, to),
			"createdb", "-h", nodeP.Host(), "-p", nodeP.Port(), "-U", "postgres", name)
		return name
	}
	db1 := generateDB(`regression\"\`, 1, 45, `\\"\\\`)
	db2 := generateDB("regression", 46, 90, "")
	pq := func(n *tapnode.Node, db, sql string) string {
		t.Helper()
		o, e, code := n.PSQLConnstr(connstr(n, db), sql, true)
		if code != 0 {
			t.Fatalf("%s psql %q: %s", n.Name(), sql, e)
		}
		return strings.TrimSpace(o)
	}
	pq(nodeP, db1, "CREATE TABLE tbl1 (a text)")
	pq(nodeP, db1, "INSERT INTO tbl1 VALUES('first row')")
	pq(nodeP, db2, "CREATE TABLE tbl2 (a text)")
	const slotname = "physical_slot"
	pq(nodeP, db2, "SELECT pg_create_physical_replication_slot('"+slotname+"')")

	backup1 := nodeP.Backup("backup_1")
	nodeS := tapnode.InitFromBackupGoopg(t, repo, "node_s", nodeP, backup1, true)
	nodeS.AppendConf("primary_slot_name = '" + slotname + "'")
	nodeS.AppendConf("primary_conninfo = '" + nodeP.ConnStr() + "'")
	nodeS.AppendConf("hot_standby_feedback = on")
	hostS := socketDir(nodeS)
	nodeS.Start()
	nodeT := tapnode.InitFromBackupGoopg(t, repo, "node_t", nodeP, backup1, true)
	hostT := socketDir(nodeT)
	nodeT.Start()
	nodeT.Promote()
	nodeT.Stop(tapnode.StopFast)

	sub := func(dry bool, n *tapnode.Node, host string, pubConn string, extra ...string) []string {
		a := []string{"pg_createsubscriber", "--verbose"}
		if dry {
			a = append(a, "--dry-run")
		}
		a = append(a, "--pgdata", n.DataDir(), "--publisher-server", pubConn, "--socketdir", host, "--subscriber-port", n.Port())
		return append(a, extra...)
	}
	dbs := []string{"--database", db1, "--database", db2}
	commandFails("target server is not in recovery", sub(true, nodeT, hostT, connstr(nodeP, db1), dbs...)...)
	commandFails("standby is up and running", sub(true, nodeS, hostS, connstr(nodeP, db1), dbs...)...)
	commandFails("subscriber data directory is not a copy of the source database cluster", sub(false, nodeF, hostF, connstr(nodeP, db1), dbs...)...)

	backup2 := nodeS.Backup("backup_2")
	nodeC := tapnode.InitFromBackupGoopg(t, repo, "node_c", nodeS, backup2, true)
	adjustConfRemove(t, nodeC.DataDir(), "primary_slot_name")
	hostC := socketDir(nodeC)
	commandFails("primary server is in recovery", sub(true, nodeC, hostC, connstr(nodeS, db1), dbs...)...)

	nodeP.AppendConf("wal_level = replica")
	nodeP.AppendConf("max_replication_slots = 1")
	nodeP.AppendConf("max_wal_senders = 1")
	nodeP.AppendConf("max_worker_processes = 2")
	nodeP.Restart()
	nodeS.Stop(tapnode.StopFast)
	commandFails("primary contains unmet conditions on node P", sub(true, nodeS, hostS, connstr(nodeP, db1), dbs...)...)
	for _, l := range []string{"wal_level = logical", "max_replication_slots = 10", "max_wal_senders = 10", "max_worker_processes = 8"} {
		nodeP.AppendConf(l)
	}
	for _, l := range []string{"max_active_replication_origins = 1", "max_logical_replication_workers = 1", "max_worker_processes = 2"} {
		nodeS.AppendConf(l)
	}
	commandFails("standby contains unmet conditions on node S", sub(true, nodeS, hostS, connstr(nodeP, db1), dbs...)...)
	for _, l := range []string{"max_active_replication_origins = 10", "max_logical_replication_workers = 4", "max_worker_processes = 8"} {
		nodeS.AppendConf(l)
	}
	nodeP.Restart()

	const fslotname = "failover_slot"
	pq(nodeP, db1, "SELECT pg_create_logical_replication_slot('"+fslotname+"', 'pgoutput', false, false, true)")
	nodeS.Start()
	waitForReplayOf(t, nodeP, nodeS)
	nodeS.SafePSQL("postgres", "SELECT pg_sync_replication_slots()")
	is(nodeS.SafePSQL("postgres", "SELECT slot_name FROM pg_replication_slots WHERE slot_name = '"+fslotname+"' AND synced AND NOT temporary"),
		"failover_slot", "failover slot is synced")

	pq(nodeP, db1, "INSERT INTO tbl1 VALUES('second row')")
	waitForReplayOf(t, nodeP, nodeS)
	const dummySub = "regress_sub_dummy"
	pq(nodeP, db1, "CREATE SUBSCRIPTION "+dummySub+" CONNECTION 'dbname=dummy' PUBLICATION pub_dummy WITH (connect=false)")
	waitForReplayOf(t, nodeP, nodeS)
	pq(nodeP, db1, "CREATE PUBLICATION test_pub1 FOR ALL TABLES; CREATE PUBLICATION test_pub2 FOR ALL TABLES;")
	waitForReplayOf(t, nodeP, nodeS)
	is(pq(nodeS, db1, "SELECT COUNT(*) FROM pg_publication"), "2", "two pre-existing publications on subscriber")

	nodeS.Stop(tapnode.StopFast)
	commandOK("run pg_createsubscriber --dry-run on node S", sub(true, nodeS, hostS, connstr(nodeP, db1),
		"--recovery-timeout", "180", "--publication", "pub1", "--publication", "pub2",
		"--subscription", "sub1", "--subscription", "sub2", "--database", db1, "--database", db2)...)
	nodeS.Start()
	is(nodeS.SafePSQL("postgres", "SELECT pg_catalog.pg_is_in_recovery()"), "t", "standby is in recovery")
	nodeS.Stop(tapnode.StopFast)
	commandOK("run pg_createsubscriber without --databases", sub(true, nodeS, hostS, connstr(nodeP, db1), "--replication-slot", "replslot1")...)
	commandFailsLike(`options --database and -a/--all cannot be used together`, "fail if --database is used with --all",
		sub(false, nodeS, hostS, connstr(nodeP, db1), "--database", db1, "--all")...)
	commandFailsLike(`options --publication and -a/--all cannot be used together`, "fail if --publication is used with --all",
		sub(true, nodeS, hostS, connstr(nodeP, db1), "--all", "--publication", "pub1")...)

	_, allErr, _ := run(sub(true, nodeS, hostS, nodeP.ConnStr(), "--recovery-timeout", "180", "--all")...)
	count := func(re string) string { return fmt.Sprint(len(regexp.MustCompile(re).FindAllStringIndex(allErr, -1))) }
	is(count(`would create publication`), "3", "verify publications are created for all databases")
	is(count(`would create the replication slot`), "3", "verify replication slots are created for all databases")
	is(count(`would create subscription`), "3", "verify subscriptions are created for all databases")

	commandOK("run pg_createsubscriber on node S", append(sub(false, nodeS, hostS, connstr(nodeP, db1), "--verbose",
		"--recovery-timeout", "180", "--publication", "pub1", "--publication", "pub2",
		"--replication-slot", "replslot1", "--replication-slot", "replslot2",
		"--database", db1, "--database", db2), "--enable-two-phase", "--clean", "publications")...)
	is(pq(nodeP, db1, "SELECT count(*) FROM pg_replication_slots WHERE slot_name = '"+slotname+"'"), "0",
		"the physical replication slot used as primary_slot_name has been removed")
	pq(nodeP, db1, "INSERT INTO tbl1 VALUES('third row')")
	pq(nodeP, db2, "INSERT INTO tbl2 VALUES('row 1')")
	nodeS.Start()
	is(pq(nodeS, db1, "SELECT COUNT(*) FROM pg_publication;"), "0", "all publications on subscriber have been removed")
	is(nodeS.SafePSQL("postgres", "SELECT count(1) = 0 FROM pg_subscription WHERE subtwophasestate = 'd'"), "t",
		"subscriptions are created with the two-phase option enabled")
	is(nodeS.SafePSQL("postgres", "SELECT count(*) FROM pg_subscription WHERE subname = '"+dummySub+"'"), "0", "pre-existing subscription was dropped")
	subnames := strings.Split(nodeS.SafePSQL("postgres", "SELECT subname FROM pg_subscription WHERE subname ~ '^pg_createsubscriber_'"), "\n")
	if len(subnames) >= 2 {
		waitForSubscriptionSync(t, nodeS, nodeP, subnames[0])
		waitForSubscriptionSync(t, nodeS, nodeP, subnames[1])
	}
	is(pq(nodeS, db1, "SELECT count(*) FROM pg_replication_slots WHERE slot_name = '"+fslotname+"'"), "0", "failover slot was removed")
	is(pq(nodeS, db1, "SELECT * FROM tbl1"), "first row\nsecond row\nthird row", "logical replication works in database "+db1)
	is(pq(nodeS, db2, "SELECT * FROM tbl2"), "row 1", "logical replication works in database "+db2)
	sysidP := nodeP.SafePSQL("postgres", "SELECT system_identifier FROM pg_control_system()")
	sysidS := nodeS.SafePSQL("postgres", "SELECT system_identifier FROM pg_control_system()")
	ok(sysidP != sysidS, "system identifier was changed")
}

// adjustConfRemove is Cluster.pm's adjust_conf(file, name, undef): every
// line setting name is dropped from postgresql.conf.
func adjustConfRemove(t *testing.T, dataDir, name string) {
	t.Helper()
	p := filepath.Join(dataDir, "postgresql.conf")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	re := regexp.MustCompile(`^\s*` + regexp.QuoteMeta(name) + `\s*=`)
	for _, l := range strings.Split(string(data), "\n") {
		if !re.MatchString(l) {
			keep = append(keep, l)
		}
	}
	if err := os.WriteFile(p, []byte(strings.Join(keep, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

// lastLines returns the last n lines of s, for assertion diagnostics.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
