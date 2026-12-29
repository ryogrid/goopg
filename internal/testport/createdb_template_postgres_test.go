package testport

import (
	"errors"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// CREATE DATABASE ... TEMPLATE postgres copies the user's tables, as from any
// other template, or says what it cannot copy.
func TestPort_CreateDatabaseTemplatePostgres(t *testing.T) {
	c := newCluster(t, "createdb_template_postgres")
	mustInitStart(t, c)
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
	run := func(db, q string) (string, error) {
		r := runPSQL(t, c, "-qAt", "-d", db, "-c", q)
		if r.ExitCode != 0 {
			return r.Stdout, errors.New(r.Stderr)
		}
		return r.Stdout, nil
	}
	must := func(db, q, want string) {
		t.Helper()
		if got, err := run(db, q); err != nil || strings.TrimSpace(got) != want {
			t.Errorf("%s: %q, %v, want %q", q, got, err, want)
		}
	}
	const setup = `create schema s1; create table s1.a (x int primary key, t text);
		insert into s1.a select g, (select string_agg(md5(g::text || i), '') from generate_series(1, 200) i) from generate_series(1, 20) g;
		create table b (id serial, y int references s1.a check (y > 0)); insert into b (y) values (3), (4);
		create view v as select * from b; create materialized view mv as select * from s1.a;
		create table p (a int) partition by range (a); create table p1 partition of p for values from (0) to (10); insert into p values (1);
		create function f(int) returns int language sql as 'select $1 + 1'`
	must("postgres", setup, "")
	must("postgres", "create database c template postgres", "")
	for _, db := range []string{"postgres", "c"} {
		must(db, "select count(*), sum(length(t)), min(left(t, 3)) from s1.a", "20|128000|0aa")
		must(db, "select count(*), sum(length(t)) from mv", "20|128000")
		must(db, "select md5(string_agg(substr(t, 3000, 50), '' order by x)) = (select md5(string_agg(substr(t, 3000, 50), '' order by x)) from s1.a) from mv", "t")
		must(db, "select * from v order by id", "1|3\n2|4")
		must(db, "select f(1), (select count(*) from p)", "2|1")
	}
	if _, err := run("c", "insert into b (y) values (99)"); err == nil {
		t.Error("the copy lacks the foreign key")
	}
	must("c", "delete from s1.a where x = 20; insert into b (y) values (5) returning id", "4")
	must("postgres", "select count(*), sum(length(t)) from s1.a", "20|128000")

	for _, tc := range []struct{ create, drop, want string }{
		{"create type mood as enum ('x')", "drop type mood", `copying the type "mood" is not supported`},
		{"create domain d as int", "drop domain d", `copying the type "d" is not supported`},
		{"create type co as (a int)", "drop type co", `copying the type "co" is not supported`},
		{"create aggregate ag (int) (sfunc = int4pl, stype = int)", "drop aggregate ag (int)", "copying the aggregate with OID"},
		{`create collation cl from "C"`, "drop collation cl", `copying the collation "cl" is not supported`},
		{"create statistics st on id, y from b", "drop statistics st", "copying the statistics object with OID"},
	} {
		must("postgres", tc.create, "")
		if out, err := run("postgres", "create database c2 template postgres"); err == nil || !strings.Contains(out+err.Error(), tc.want) {
			t.Errorf("%s: %q, %v, want %q", tc.create, out, err, tc.want)
		}
		must("postgres", tc.drop, "")
	}
	must("postgres", "select count(*) from pg_database where datname = 'c2'", "0")
	must("postgres", "create database c2 template postgres", "")
	must("postgres", "create type mood as enum ('x')", "")
	must("postgres", "create database c3", "") // from template1
}
