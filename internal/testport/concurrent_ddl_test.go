package testport

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPort_ConcurrentDDL: sessions that change their own tables at the same time do
// not disturb each other. A statement that only looks at the tables of others must
// not take their changes for its own, or an error puts the wrong state back.
func TestPort_ConcurrentDDL(t *testing.T) {
	c := newCluster(t, "concurrent_ddl")
	mustInitStart(t, c)
	const sessions, tables = 6, 12
	var wg sync.WaitGroup
	for s := range sessions {
		var b strings.Builder
		for k := range tables {
			n := fmt.Sprintf("%d_%d", s, k)
			fmt.Fprintf(&b, `create table t%[1]s (a int primary key, t text, d int);
insert into t%[1]s select i, 'x', i from generate_series(1, 50) i;
create table p%[1]s (a int primary key references t%[1]s, b int);
begin;
alter table t%[1]s alter a type bigint;
commit;
alter table t%[1]s rename to r%[1]s;
alter table r%[1]s drop column t;
create type y%[1]s as (x int);
alter type y%[1]s alter attribute x type bigint;
create schema s%[1]s;
alter table r%[1]s set schema s%[1]s;
create domain d%[1]s as int default 1 check (value > 0);
alter domain d%[1]s rename to e%[1]s;
create type l%[1]s as enum ('a', 'b');
alter type l%[1]s rename value 'a' to 'c';
create table w%[1]s (id serial primary key, x int, l l%[1]s, e e%[1]s);
create index on w%[1]s (l) where l = 'c';
alter type l%[1]s rename to m%[1]s;
alter index w%[1]s_pkey rename to k%[1]s;
comment on table w%[1]s is 'x';
drop type m%[1]s cascade;
drop table w%[1]s;
drop domain e%[1]s;
begin;
savepoint a;
alter table s%[1]s.r%[1]s alter a type int;
rollback to a;
commit;
`, n)
		}
		wg.Go(func() {
			r, err := c.PSQLTimeout(2*time.Minute, "-qAt", "-v", "ON_ERROR_STOP=1", "-c", "select 1", "-f", writeTemp(t, b.String()))
			if err != nil || r.ExitCode != 0 {
				t.Errorf("session %d: %v %s", s, err, r.Stderr)
			}
		})
	}
	wg.Wait()
	var q strings.Builder
	for s := range sessions {
		for k := range tables {
			fmt.Fprintf(&q, "select a from s%[1]d_%[2]d.r%[1]d_%[2]d where a = 30;\n", s, k)
		}
	}
	r := runPSQL(t, c, "-qAt", "-c", "set enable_seqscan = off", "-f", writeTemp(t, q.String()))
	if got := strings.Count(r.Stdout, "30\n"); got != sessions*tables || r.Stderr != "" {
		t.Errorf("%d of %d tables have their index: %s", got, sessions*tables, r.Stderr)
	}
}

// TestPort_ChangeAfterRollbackTo: what a transaction has changed and undone with
// ROLLBACK TO can be changed by others while it is still open.
func TestPort_ChangeAfterRollbackTo(t *testing.T) {
	c := newCluster(t, "change_after_rollback_to")
	mustInitStart(t, c)
	run := func(q string) string {
		t.Helper()
		r := runPSQL(t, c, "-qAt", "-v", "ON_ERROR_STOP=1", "-c", q)
		if r.ExitCode != 0 {
			t.Fatalf("%s: %s", q, r.Stderr)
		}
		return strings.TrimSpace(r.Stdout)
	}
	run(`create table t1 (a int primary key); create table t2 (a int primary key); create table t3 (a int); create sequence s;
		create function f() returns int language sql as 'select 1'; create publication p; create domain d as int`)
	p, err := c.StartPSQL([]string{"-qAt"}, `begin; insert into t3 values (1); alter table t3 add column kept int; savepoint x;
drop table t1; alter table t2 add column b int; alter table t2 rename a to z; drop sequence s; drop function f; alter publication p add table t2;
alter domain d add check (value > 0); rollback to x; select pg_sleep(600);
`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()
	waitGoopgRow(t, c, "select count(*) from pg_stat_activity where query like '%pg_sleep(600)%' and wait_event = 'PgSleep'", "1")
	run("set lock_timeout = '5s'; drop table t1; alter table t2 add column c int; alter table t2 rename a to y; insert into t2 values (1, 2)")
	run("drop sequence s; drop function f(); alter publication p add table t2; alter domain d add check (value > 1)")
	if got := run("select y, c from t2"); got != "1|2" {
		t.Errorf("t2: %q", got)
	}
	// What was not undone is still hidden.
	if got := run("select count(*) from pg_attribute where attrelid = 't3'::regclass and attname = 'kept'"); got != "0" {
		t.Errorf("the column of the open transaction is seen: %s", got)
	}
}

// writeTemp puts text in a file for psql -f.
func writeTemp(t *testing.T, text string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "script.sql")
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}
