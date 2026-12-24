package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// DROP SCHEMA lists every object of the schema and what depends on it, and
// with CASCADE drops them. The texts are PostgreSQL's.
func TestPort_DropSchemaMembers(t *testing.T) {
	c := newCluster(t, "drop_schema_members")
	mustInitStart(t, c)
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
	run := func(db, q string) (string, string) {
		r := runPSQL(t, c, "-qAt", "-d", db, "-c", q)
		return strings.TrimSpace(r.Stdout), r.Stderr
	}
	must := func(db, q, want string) {
		t.Helper()
		if got, stderr := run(db, q); got != want || strings.Contains(stderr, "ERROR") {
			t.Errorf("%s: %q, %s, want %q", q, got, stderr, want)
		}
	}
	const setup = `create schema x; create table x.t (a serial primary key, b text); create view x.v as select * from x.t; create view w as select * from x.t;
		create sequence x.sq; create type x.mood as enum ('a'); create domain x.d as int; create type x.co as (a int);
		create function x.f(int) returns int language sql as 'select 1'; create aggregate x.ag(int) (sfunc = int4pl, stype = int); create procedure x.pr() language sql as 'select 1';
		create collation x.cl from "C"; create statistics x.st on a, b from x.t; create operator x.### (leftarg = int, rightarg = int, function = int4pl);
		create materialized view x.mv as select 1 a; create index i on x.t (b); create type x.ra as range (subtype = int);
		create text search dictionary x.di (template = simple); create text search configuration x.cf (parser = default);
		create table u (m x.mood, n int default nextval('x.sq'), r int references x.t);
		create conversion x.cv for 'LATIN1' to 'UTF8' from iso8859_1_to_utf8;
		create operator class x.oc for type int4 using btree as operator 1 < (int4, int4), function 1 btint4cmp(int4, int4)`
	must("postgres", setup, "")
	must("postgres", "create database other", "")
	must("other", "create aggregate ag2 (int) (sfunc = int4pl, stype = int); create view v2 as select 1 a", "")

	const members = `table x.t depends on schema x
view w depends on table x.t
constraint u_r_fkey on table u depends on table x.t
view x.v depends on schema x
sequence x.sq depends on schema x
default value for column n of table u depends on sequence x.sq
type x.mood depends on schema x
column m of table u depends on type x.mood
type x.d depends on schema x
type x.co depends on schema x
function x.f(integer) depends on schema x
function x.ag(integer) depends on schema x
function x.pr() depends on schema x
collation x.cl depends on schema x
operator x.###(integer,integer) depends on schema x
materialized view x.mv depends on schema x
type x.ra depends on schema x
text search dictionary x.di depends on schema x
text search configuration x.cf depends on schema x
conversion x.cv depends on schema x
operator family x.oc for access method btree depends on schema x
`
	var cascaded strings.Builder
	for l := range strings.Lines(members) {
		obj, _, _ := strings.Cut(l, " depends on ")
		cascaded.WriteString("drop cascades to " + obj + "\n")
	}
	expect := func(q, want string) {
		t.Helper()
		if _, stderr := run("postgres", q); !strings.Contains(stderr, want) {
			t.Errorf("%s:\n%s\nwant:\n%s", q, stderr, want)
		}
	}
	expect("drop schema x", "cannot drop schema x because other objects depend on it\nDETAIL:  "+members)
	drop := "drop cascades to 21 other objects\nDETAIL:  " + cascaded.String()
	expect("begin; drop schema x cascade; rollback", drop)
	must("postgres", "insert into x.t (b) values ('b') returning a; insert into u values ('a', default, 1) returning n; select x.f(1), x.ag(a) from x.t", "1\n1\n1|1")
	expect("drop schema x cascade", drop)
	expect("drop schema public cascade", "drop cascades to table u")

	// ag2: goopg shows the aggregates of every database.
	const left = `select 'c', relname::text from pg_class where oid >= 16384 and relname !~ '^pg_toast' union all select 't', typname from pg_type where oid >= 16384
		union all select 'p', proname from pg_proc where oid >= 16384 and proname <> 'ag2' union all select 'o', oprname from pg_operator where oid >= 16384
		union all select 'l', collname from pg_collation where oid >= 16384 union all select 's', stxname from pg_statistic_ext
		union all select 'v', conname from pg_conversion where oid >= 16384 union all select 'f', opfname from pg_opfamily where oid >= 16384
		union all select 'y', opcname from pg_opclass where oid >= 16384 union all select 'g', cfgname from pg_ts_config where oid >= 16384
		union all select 'd', dictname from pg_ts_dict where oid >= 16384 union all select 'n', nspname from pg_namespace where oid >= 16384 or nspname = 'public'`
	must("postgres", left, "")
	restartAfter(t, c, false)
	must("postgres", left, "")
	must("other", "select ag2(a) from v2", "1")
	must("postgres", "create schema public; create schema only_f; create function only_f.f() returns int language sql as 'select 1'", "")
	expect("drop schema only_f", "function only_f.f() depends on schema only_f")

	// Two schemas at once: what one has of the other is no obstacle.
	must("postgres", "create schema a; create schema b; create table a.t (x int primary key); create table b.t (x int references a.t); drop schema a, b cascade; select count(*) from pg_class where relname = 't'", "0")
}
