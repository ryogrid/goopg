package testport

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// uncommittedDDLSetup makes one object of each kind in the schema x.
const uncommittedDDLSetup = `
DROP SCHEMA IF EXISTS x, x2, x3, x4 CASCADE;
CREATE SCHEMA x; CREATE SCHEMA x2; SET search_path = x;
CREATE TYPE en AS ENUM ('a', 'b'); CREATE TYPE ct AS (a int, b text); CREATE DOMAIN dm AS int CHECK (value > 0); CREATE TYPE rg AS RANGE (subtype = int4);
CREATE TABLE t (a int, e en, c ct, d dm); INSERT INTO t VALUES (1, 'a', row(1, 'x'), 5);
CREATE TABLE t2 (a int PRIMARY KEY, b int); INSERT INTO t2 VALUES (1, 2); CREATE INDEX t2b ON t2 (b); COMMENT ON TABLE t2 IS 'c1'; CREATE STATISTICS st ON a, b FROM t2;
CREATE VIEW v AS SELECT a FROM t2; CREATE SEQUENCE sq; CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'select 1'; CREATE AGGREGATE ag(int) (sfunc = int4pl, stype = int);
CREATE FOREIGN DATA WRAPPER fw; CREATE SERVER srv FOREIGN DATA WRAPPER fw OPTIONS (a '1'); CREATE FOREIGN TABLE ft (a int, b en) SERVER srv; CREATE USER MAPPING FOR isor SERVER srv OPTIONS (u 'x');
CREATE OPERATOR === (leftarg = int, rightarg = int, function = int4eq); CREATE COLLATION x.cc FROM "C"; CREATE PUBLICATION pb; CREATE ACCESS METHOD am2 TYPE TABLE HANDLER heap_tableam_handler;
CREATE TABLE p (a int) PARTITION BY LIST (a); CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1); INSERT INTO p VALUES (1); CREATE TABLE p2 (a int); INSERT INTO p2 VALUES (2);
CREATE TABLE par (a int); INSERT INTO par VALUES (1); CREATE TABLE ch () INHERITS (par); INSERT INTO ch VALUES (2);
CREATE TABLE inh (a int); INSERT INTO inh VALUES (3); CREATE RULE r1 AS ON INSERT TO inh DO NOTHING; CREATE POLICY po ON t2;
CREATE FUNCTION tg() RETURNS trigger LANGUAGE plpgsql AS 'begin return new; end'; CREATE TRIGGER tr BEFORE INSERT ON inh EXECUTE FUNCTION tg()`

// uncommittedDDLCleanup removes the objects that no schema holds.
var uncommittedDDLCleanup = []string{
	`DROP FOREIGN DATA WRAPPER IF EXISTS fw CASCADE`, `DROP PUBLICATION IF EXISTS pb, pb2`, `DROP ACCESS METHOD IF EXISTS am2`,
	`DROP SEQUENCE IF EXISTS public.sq3`, `DROP OWNED BY isor`, `REVOKE ALL ON PARAMETER work_mem FROM isor`, `DROP ROLE isor`, `DROP ROLE IF EXISTS isor2`, `CREATE ROLE isor`,
}

// uncommittedDDL is a list of commands, each with queries whose answer it
// changes.
var uncommittedDDL = []struct{ ddl, query string }{
	{`drop type en cascade`, `select 'x.t'::regclass::text, format_type(atttypid,atttypmod) from pg_attribute where attrelid='x.ft'::regclass and attnum=2; select 'a'::en`},
	{`create type en3 as enum ('q')`, `select 'q'::en3`},
	{`alter type en rename to en9`, `select 'a'::en; select 'x.en'::regtype`},
	{`alter type en add value 'c'`, `select string_agg(enumlabel, ',' order by enumsortorder) from pg_enum where enumtypid = 'x.en'::regtype`},
	{`alter type en rename value 'a' to 'z'`, `select 'a'::en; select e from t`},
	{`alter type ct add attribute z int`, `select row(1,'x')::ct`},
	{`alter type ct rename to ct9`, `select row(1,'x')::ct; select c from t`},
	{`drop type ct cascade`, `select row(1,'x')::ct`},
	{`create type ct4 as (q int)`, `select row(1)::ct4`},
	{`drop domain dm cascade`, `select 5::dm; select -1::dm`},
	{`alter domain dm drop constraint dm_check`, `select 0::dm`},
	{`alter domain dm rename to dm9`, `select 5::dm`},
	{`create domain dm4 as int`, `select 5::dm4`},
	{`create type rg4 as range(subtype=int4)`, `select '[1,2)'::rg4`},
	{`drop type rg`, `select '[1,2)'::rg`},
	{`alter type en set schema x2`, `select to_regtype('x.en'), to_regtype('x2.en')`},
	{`create table n1(a int)`, `select * from n1; select to_regclass('n1')`},
	{`drop table t2 cascade`, `select * from t2`},
	{`alter table t2 rename to t9`, `select to_regclass('t2'), to_regclass('t9')`},
	{`alter table t2 rename column b to bb`, `select string_agg(attname,',') from pg_attribute where attrelid='x.t2'::regclass and attnum>0`},
	{`create view v9 as select 1`, `select * from v9`},
	{`alter foreign table ft add column z int`, `select string_agg(attname,',') from pg_attribute where attrelid='x.ft'::regclass and attnum>0`},
	{`drop foreign table ft`, `select to_regclass('ft')`},
	{`create index i9 on t2(a)`, `select to_regclass('i9'), count(*) from pg_index where indrelid='x.t2'::regclass`},
	{`drop index t2b`, `select to_regclass('t2b'); select pg_get_indexdef('x.t2b'::regclass)`},
	{`comment on table t2 is 'c2'`, `select obj_description('x.t2'::regclass)`},
	{`create sequence sq2`, `select to_regclass('sq2'); select nextval('sq2') is null; select sequencename from pg_sequences order by 1; select sequence_name from information_schema.sequences order by 1`},
	{`alter sequence sq rename to sq9`, `select nextval('sq') is null`},
	{`create sequence public.sq3`, `select nextval('sq3') is null`},
	{`drop sequence sq`, `select to_regclass('sq')`},
	{`create function g() returns int language sql as 'select 2'`, `select g()`},
	{`create or replace function f() returns int language sql as 'select 2'`, `select f()`},
	{`drop function f()`, `select f()`},
	{`alter function f() rename to f9`, `select f()`},
	{`alter function f() set schema x2`, `select x.f(); select x2.f()`},
	{`create procedure pr() language sql as 'select 1'`, `call pr()`},
	{`drop aggregate ag(int)`, `select ag(a) from t2`},
	{`create aggregate ag2(int)(sfunc=int4pl,stype=int)`, `select ag2(a) from t2`},
	{`create schema x3`, `select to_regnamespace('x3'); select nspname from pg_namespace where nspname='x3'`},
	{`alter schema x2 rename to x4`, `select to_regnamespace('x2')`},
	{`drop schema x2`, `select to_regnamespace('x2')`},
	{`create server srv2 foreign data wrapper fw`, `select srvname from pg_foreign_server`},
	{`alter server srv options (set a '2')`, `select srvoptions from pg_foreign_server`},
	{`alter server srv rename to srv9`, `select srvname from pg_foreign_server`},
	{`alter foreign data wrapper fw options (add q '1')`, `select fdwoptions from pg_foreign_data_wrapper`},
	{`alter user mapping for isor server srv options (set u 'y')`, `select umoptions from pg_user_mappings`},
	{`drop user mapping for isor server srv`, `select umoptions from pg_user_mappings`},
	{`create role isor2`, `select rolname from pg_roles where rolname='isor2'; select to_regrole('isor2')`},
	{`alter role isor createdb`, `select rolcreatedb from pg_roles where rolname='isor'`},
	{`grant select on t2 to isor`, `select has_table_privilege('isor','x.t2','select')`},
	{`grant usage on schema x to isor`, `select has_schema_privilege('isor','x','usage')`},
	{`grant set on parameter work_mem to isor`, `select count(*) from pg_parameter_acl; select count(*) from pg_shdepend where refobjid = 'isor'::regrole`},
	{`grant isor to pg_monitor`, `select count(*) from pg_auth_members where roleid = 'isor'::regrole`},
	{`create operator ==== (leftarg=int,rightarg=int,function=int4eq)`, `select 1 ==== 1`},
	{`drop operator === (int,int)`, `select 1 === 1`},
	{`create collation co2 from "C"`, `select collname from pg_collation where collname = 'co2'`},
	{`create cast (dm as text) with inout as implicit`, `select count(*) from pg_cast where castsource='x.dm'::regtype`},
	{`create statistics st2 on a,b from t2`, `select stxname from pg_statistic_ext order by 1`},
	{`drop statistics st`, `select stxname from pg_statistic_ext order by 1`},
	{`create publication pb2`, `select pubname from pg_publication order by 1`},
	{`drop publication pb`, `select pubname from pg_publication order by 1`},
	{`alter publication pb add table t2`, `select tablename from pg_publication_tables`},
	{`drop access method am2`, `select amname from pg_am where amname='am2'`},
	{`create table p3 partition of p for values in (3)`, `select count(*) from pg_inherits where inhparent='x.p'::regclass; select tableoid::regclass from p`},
	{`alter table t2 add constraint ck check (a>0)`, `select conname from pg_constraint where conrelid='x.t2'::regclass order by 1`},
	{`alter table t2 set (fillfactor=50)`, `select reloptions from pg_class where oid='x.t2'::regclass`},
	{`alter table p attach partition p2 for values in (2)`, `select * from p; select relispartition from pg_class where oid = 'x.p2'::regclass`},
	{`alter table p detach partition p1`, `select tableoid::regclass from p; select count(*) from pg_inherits where inhparent = 'x.p'::regclass`},
	{`alter table inh inherit par`, `select * from par; select count(*) from pg_inherits where inhparent = 'x.par'::regclass`},
	{`alter table ch no inherit par`, `select * from par; select count(*) from pg_inherits where inhparent = 'x.par'::regclass`},
	{`drop table ch`, `select * from par; select to_regclass('ch'); select count(*) from pg_class where relname = 'ch'`},
	{`drop index t2b; create index t2b on t2 (a, b)`, `select pg_get_indexdef('x.t2b'::regclass)`},
	{`drop table t2 cascade; create table t2 (z int)`, `select * from t2; select count(*) from pg_attribute where attrelid = 'x.t2'::regclass and attnum > 0`},
	{`drop function f(); create function f() returns text language sql as $$ select 'new' $$`, `select f()`},
	{`truncate t2; insert into t2 values (7, 8)`, `select * from t2`},
	{`drop trigger tr on inh`, `select tgname from pg_trigger where tgrelid='x.inh'::regclass`},
	{`create trigger tr2 before insert on inh execute function tg()`, `select tgname from pg_trigger where tgrelid='x.inh'::regclass`},
	{`drop policy po on t2`, `select polname from pg_policy`},
	{`drop rule r1 on inh`, `select rulename from pg_rewrite where ev_class = 'x.inh'::regclass`},
	{`drop view v`, `select * from v`},
	{`create or replace view v as select a, 1 as z from t2`, `select * from v`},
	{`drop collation x.cc`, `select collname from pg_collation where collname = 'cc'`},
	{`alter default privileges in schema x grant select on tables to isor`, `select count(*) from pg_default_acl`},
	{`alter table t2 alter b set default 5`, `select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 'x.t2'::regclass`},
	{`alter table t2 owner to isor`, `select pg_get_userbyid(relowner) from pg_class where oid='x.t2'::regclass`},
}

// uncommittedAnswers runs the queries of a list one by one: an error does not
// keep the next one from running.
func uncommittedAnswers(conn *sql.Conn, queries string) string {
	var out []string
	for _, q := range strings.Split(queries, "; ") {
		out = append(out, sessionQuery(conn, q))
	}
	return strings.Join(out, " / ")
}

// Other sessions see a DDL command when its transaction commits, all of it,
// and never if it rolls back. The own transaction sees it at once. Commands
// that keep readers out (AccessExclusiveLock) may also make them wait.
func TestPort_UncommittedDDLIsHidden(t *testing.T) {
	c := newRewriteCluster(t, "uncommitted-ddl")
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	conn := func() *sql.Conn {
		cn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return cn
	}
	admin := conn()
	defer admin.Close()
	must := func(cn *sql.Conn, q string) {
		t.Helper()
		if _, err := cn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	must(admin, `CREATE ROLE isor`)
	for _, k := range uncommittedDDL {
		for _, q := range uncommittedDDLCleanup {
			must(admin, q)
		}
		must(admin, uncommittedDDLSetup)
		a, b := conn(), conn()
		must(a, `SET search_path = x, public`)
		must(b, `SET search_path = x, public`)
		must(b, `SET lock_timeout = '200ms'`)

		before := uncommittedAnswers(b, k.query)
		check := func(when, got, want string) {
			t.Helper()
			if got != want {
				t.Errorf("%s\n %s, %s\n got  %s\n want %s", k.ddl, when, k.query, got, want)
			}
		}
		must(a, `BEGIN`)
		must(a, k.ddl)
		if got := uncommittedAnswers(b, k.query); !strings.Contains(got, "canceling statement due to lock timeout") {
			check("another session before the end", got, before)
		}
		must(a, `ROLLBACK`)
		check("own session after ROLLBACK", uncommittedAnswers(a, k.query), before)
		check("another session after ROLLBACK", uncommittedAnswers(b, k.query), before)

		// The queries of the own transaction may fail, so they run after COMMIT;
		// one of them must show that the command did something.
		must(a, `BEGIN`)
		must(a, k.ddl)
		must(a, `SAVEPOINT s`)
		var own []string
		for _, q := range strings.Split(k.query, "; ") {
			own = append(own, sessionQuery(a, q))
			must(a, `ROLLBACK TO s`)
		}
		if got := uncommittedAnswers(b, k.query); !strings.Contains(got, "canceling statement due to lock timeout") {
			check("another session after ROLLBACK TO", got, before)
		}
		must(a, `COMMIT`)
		after := strings.Join(own, " / ")
		if after == before {
			t.Errorf("%s\n %s does not show the change to its own transaction: %s", k.ddl, k.query, after)
		}
		check("another session after COMMIT", uncommittedAnswers(b, k.query), after)
		check("own session after COMMIT", uncommittedAnswers(a, k.query), after)
		a.Close()
		b.Close()
	}
}

// uncommittedDDLScript has the steps of two sessions with the answer of the
// last command of each, empty if it returns no rows.
var uncommittedDDLScript = []struct {
	session     int
	query, want string
}{
	{0, `create schema z; set search_path=z; set lock_timeout='300ms'; create table t(a int, b int); insert into t values (1,2); create table p(a int) partition by list(a); create table p1 partition of p for values in (1); create table p2(a int); create table n(a int)`, ``},
	{1, `set search_path=z; set lock_timeout='300ms'; prepare q as select * from t; prepare e as select count(*) from p`, ``},
	{1, `execute q`, `1|2`},
	{0, `begin; alter table t add column c int default 5`, ``},
	{1, `execute q`, `ERROR: canceling statement due to lock timeout (55P03)`},
	{1, `select * from t`, `ERROR: canceling statement due to lock timeout (55P03)`},
	{0, `commit`, ``},
	{1, `execute q`, `ERROR: cached plan must not change result type (0A000)`},
	{1, `select * from t`, `1|2|5`},
	{0, `begin; alter table t drop column b; savepoint s; alter table t drop column c`, ``},
	{0, `select * from t`, `1`},
	{0, `rollback to s; select * from t`, `1|5`},
	{0, `rollback`, ``},
	{1, `select * from t`, `1|2|5`},
	{0, `begin; create table u(x int); insert into u values (9); create view w as select * from u; create type en as enum('a'); create function f(e en) returns text language sql as 'select e::text'`, ``},
	{1, `select * from w`, `ERROR: relation "w" does not exist at column 15 (42P01)`},
	{1, `select f('a')`, `ERROR: function f(unknown) does not exist at column 8 (42883)`},
	{0, `prepare transaction 'x1'`, ``},
	{0, `select * from u`, `ERROR: relation "u" does not exist at column 15 (42P01)`},
	{1, `select * from u`, `ERROR: relation "u" does not exist at column 15 (42P01)`},
	{1, `commit prepared 'x1'`, ``},
	{0, `select f('a'), x from w`, `a|9`},
	{1, `select f('a'), x from w`, `a|9`},
	{0, `begin; drop view w; drop table u; prepare transaction 'x2'`, ``},
	{1, `rollback prepared 'x2'`, ``},
	{1, `select * from w`, `9`},
	{0, `begin; drop table u cascade; create table u(y text); insert into u values ('new')`, ``},
	{0, `select * from u`, `new`},
	{0, `commit`, ``},
	{1, `select * from u`, `new`},
	{0, `begin; alter table p attach partition p2 for values in (2); insert into p values (2)`, ``},
	{0, `select tableoid::regclass, a from p`, `p2|2`},
	{0, `select count(*) from p1`, `0`},
	{1, `execute e`, `0`},
	{0, `commit`, ``},
	{1, `execute e`, `1`},
	{0, `alter table p detach partition nosuch`, `ERROR: relation "nosuch" does not exist (42P01)`},
	{0, `alter table p detach partition n`, `ERROR: relation "n" is not a partition of relation "p" (42P01)`},
	{0, `alter table t detach partition n`, `ERROR: ALTER action DETACH PARTITION cannot be performed on relation "t" (42809)`},
	{0, `create access method am2 type table handler heap_tableam_handler; drop access method if exists am2`, ``},
	{0, `select count(*) from pg_am where amname='am2'`, `0`},
	{0, `create event trigger et on ddl_command_start execute function nosuch()`, `ERROR: function nosuch() does not exist (42883)`},
	{0, `create conversion public.cv for 'LATIN1' to 'UTF8' from iso8859_1_to_utf8; create conversion public.cv2 for 'LATIN1' to 'UTF8' from iso8859_1_to_utf8; drop conversion if exists public.cv`, ``},
	{0, `select conname from pg_conversion where conname like 'cv%'`, `cv2`},
	{0, `begin; create role r1x`, ``},
	{1, `select count(*) from pg_roles where rolname='r1x'`, `0`},
	{0, `rollback`, ``},
	{1, `select count(*) from pg_roles where rolname='r1x'`, `0`},
	{0, `begin; comment on table t is 'A'`, ``},
	{1, `comment on table t is 'B'`, `ERROR: canceling statement due to lock timeout (55P03)`},
	{0, `rollback`, ``},
	{1, `comment on table t is 'B'`, ``},
	{0, `select obj_description('t'::regclass)`, `B`},
}

// Cached plans, savepoints and prepared transactions with uncommitted DDL. The
// steps are single messages: what the last command of a message has written,
// the next message sees, also if the message began the block.
func TestPort_UncommittedDDLSessions(t *testing.T) {
	c := newRewriteCluster(t, "uncommitted-ddl-sessions")
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var conns [2]*sql.Conn
	for i := range conns {
		if conns[i], err = db.Conn(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer conns[i].Close()
	}
	for _, s := range uncommittedDDLScript {
		if got := sessionQuery(conns[s.session], s.query); got != s.want {
			t.Errorf("session %d: %s\n got  %s\n want %s", s.session, s.query, got, s.want)
		}
	}
}
