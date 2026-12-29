package testport

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// userFiles lists the files of relations made by users in the database postgres.
func userFiles(t *testing.T, dir string) map[string]bool {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "base", "5", "[0-9]*"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]bool{}
	for _, p := range paths {
		name := filepath.Base(p)
		number, _, _ := strings.Cut(name, "_")
		if n, _ := strconv.Atoi(number); n >= 16384 {
			files[name] = true
		}
	}
	return files
}

// TestPort_SavepointFiles: the files that a subtransaction made go when it is rolled
// back, although the transaction commits (AtSubAbort_smgr).
func TestPort_SavepointFiles(t *testing.T) {
	c := newCluster(t, "savepoint_files")
	mustInitStart(t, c)
	run := func(q string) string {
		t.Helper()
		r := runPSQL(t, c, "-qAt", "-v", "ON_ERROR_STOP=1", "-c", q)
		if r.ExitCode != 0 {
			t.Fatalf("%s: %s", q, r.Stderr)
		}
		return strings.TrimSpace(r.Stdout)
	}
	run("create table b (a int, t text); insert into b select i, repeat(md5(i::text), 200) from generate_series(1, 100) i")
	const table = "create table q (a int primary key, t text); insert into q values (1, 'x'); "
	for _, tc := range []struct{ name, sub string }{
		{"table", table},
		{"unlogged", strings.Replace(table, "table", "unlogged table", 1)},
		{"temporary", strings.Replace(table, "table", "temp table", 1)},
		{"as", "create table q as select * from b"},
		{"matview", "create materialized view q as select * from b; refresh materialized view q"},
		{"index", "create index on b (a)"},
		{"sequence", "create sequence q; select nextval('q')"},
		{"partition", "create table q (a int primary key) partition by range (a); create table q1 partition of q for values from (0) to (9); insert into q values (1)"},
		{"released", "savepoint u; " + table + "release u"},
		{"dropped", table + "drop table q"},
		{"truncated", table + "truncate q; insert into q values (1, 'x')"},
		{"rewrite", "truncate b; insert into b values (1, 'x'); alter table b alter a type bigint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := userFiles(t, c.DataDir())
			run("begin; insert into b values (0, 'z'); savepoint s; " + tc.sub + "; rollback to s; insert into b values (0, 'z'); commit")
			for f := range userFiles(t, c.DataDir()) {
				if !before[f] && !strings.HasSuffix(f, "_fsm") && !strings.HasSuffix(f, "_vm") {
					t.Errorf("file %s is left", f)
				}
			}
		})
	}
	// Nor does a dropped sequence or unlogged table leave files.
	all := userFiles(t, c.DataDir())
	run("create sequence q; create unlogged table q1 (a serial primary key, t text); insert into q1 (t) values ('x')")
	run("drop sequence q; drop table q1")
	run("begin; create sequence q; rollback")
	for f := range userFiles(t, c.DataDir()) {
		if !all[f] {
			t.Errorf("file %s is left after DROP or ROLLBACK", f)
		}
	}
	before := len(userFiles(t, c.DataDir()))
	run("do $$ begin insert into b values (0, 'z'); begin " + table + " raise 'e'; exception when others then null; end; end $$")
	// The files are gone before the transaction ends.
	run("begin; insert into b values (0, 'z'); savepoint s; " + table + "rollback to s; do $$ begin if (select count(*) from pg_ls_dir('base/5') f where f ~ '^[0-9]{5,}$' and f::int >= 16384) > " +
		strconv.Itoa(before) + " then raise 'files are left'; end if; end $$; commit")
	// A table that is dropped in a subtransaction stays.
	run("begin; create table k (a int primary key); savepoint s; drop table k; rollback to s; insert into k values (1); commit")
	if got := run("select (select count(*) from k), (select count(*) from b)"); got != "1|126" {
		t.Errorf("rows of k and b: %s", got)
	}
	// Replay makes the files again and removes them with the commit.
	files := userFiles(t, c.DataDir())
	if err := c.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	var left []string
	for f := range userFiles(t, c.DataDir()) {
		if !files[f] && !strings.Contains(f, "_") {
			left = append(left, f)
		}
	}
	if sort.Strings(left); len(left) > 0 {
		t.Errorf("files after replay: %v", left)
	}
	if got := run("select (select count(*) from k), (select count(*) from b)"); got != "1|126" {
		t.Errorf("rows of k and b after a crash: %s", got)
	}
}

// TestPort_NoFileOfCrashedTransaction: after a crash a new relation does not get
// the number, and with it the file, of one that a lost transaction made. The OID
// counter is logged (XLOG_NEXTOID), and a number with a file is not used
// (GetNewRelFileNumber).
func TestPort_NoFileOfCrashedTransaction(t *testing.T) {
	c := newCluster(t, "crash_oid")
	mustInitStart(t, c)
	run := func(q string) string {
		t.Helper()
		r := runPSQL(t, c, "-qAt", "-v", "ON_ERROR_STOP=1", "-c", q)
		if r.ExitCode != 0 {
			t.Fatalf("%s: %s", q, r.Stderr)
		}
		return strings.TrimSpace(r.Stdout)
	}
	number := func(s string) int {
		t.Helper()
		n, err := strconv.Atoi(s)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	run("create table a (i int, v text); insert into a select i, md5(i::text) from generate_series(1, 1000) i")
	p, err := c.StartPSQL([]string{"-qAt"}, "begin; create table lost as select * from a; create table lost2 as select * from a; select 'lost2'::regclass::oid; insert into a values (0); select pg_sleep(600);\n")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()
	waitGoopgRow(t, c, "select count(*) from pg_stat_activity where query like '%pg_sleep(600)%' and wait_event = 'PgSleep'", "1")
	lost := 0
	for f := range userFiles(t, c.DataDir()) {
		if n, _ := strconv.Atoi(f); n < 1<<20 {
			lost = max(lost, n)
		}
	}
	run("checkpoint; create table committed (i int)") // the WAL of lost is written
	if err := c.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if n := number(run("create table n (i int, v text); select 'n'::regclass::oid")); n <= lost {
		t.Errorf("OID %d is given out again, the lost relations went up to %d", n, lost)
	}
	run("insert into n values (1, 'x')")
	run("vacuum n")
	if got := run("select * from n"); got != "1|x" {
		t.Errorf("n: %q", got)
	}

	// Files in the way of the next numbers, with pages of something else.
	page, err := os.ReadFile(filepath.Join(c.DataDir(), run("select pg_relation_filepath('a')")))
	if err != nil {
		t.Fatal(err)
	}
	next := number(run("create table m (i int); select 'm'::regclass::oid"))
	for i := next + 1; i < next+60; i++ {
		f, err := os.OpenFile(filepath.Join(c.DataDir(), "base", "5", strconv.Itoa(i)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(page)
		f.Close()
	}
	run("create table o (i int primary key, v text)")
	run("insert into o values (1, 'x'); create sequence s; create index on o (v)")
	run("vacuum full o")
	run("reindex table o")
	run("vacuum o")
	if got := run("select *, nextval('s') from o where v = 'x'"); got != "1|x|1" {
		t.Errorf("o: %q", got)
	}

	// A clean restart does not skip the OIDs that were logged in advance.
	run("checkpoint")
	last := number(run("create table l1 (i int); select 'l1'::regclass::oid"))
	if err := c.Restart("fast"); err != nil {
		t.Fatal(err)
	}
	if n := number(run("create table l2 (i int); select 'l2'::regclass::oid")); n <= last || n > last+20 {
		t.Errorf("OID %d after %d and a clean restart", n, last)
	}
}
