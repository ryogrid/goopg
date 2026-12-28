package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

func userTypeCluster(t *testing.T, name string) *cluster.Cluster {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	c := newCluster(t, name)
	mustInitStart(t, c)
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
	return c
}

// userTypeSteps runs statements, each with the error it must give or "".
func userTypeSteps(t *testing.T, c *cluster.Cluster, steps [][2]string) {
	t.Helper()
	for _, s := range steps {
		r := runPSQL(t, c, "-qAt", "-c", s[0])
		if s[1] == "" && strings.Contains(r.Stderr, "ERROR") || !strings.Contains(r.Stderr, s[1]) {
			t.Errorf("%s: %s, want %q", s[0], r.Stderr, s[1])
		}
	}
}

func userTypeWant(t *testing.T, c *cluster.Cluster, when string, wants [][2]string) {
	t.Helper()
	for _, w := range wants {
		r := runPSQL(t, c, "-qAt", "-c", w[0])
		if got := strings.TrimSpace(r.Stdout); got != w[1] || r.Stderr != "" {
			t.Errorf("%s: %s:\n%s%s\nwant\n%s", when, w[0], got, r.Stderr, w[1])
		}
	}
}

// userTypeRestarts calls check after a clean stop and after a crash.
func userTypeRestarts(t *testing.T, c *cluster.Cluster, check func(when string)) {
	t.Helper()
	check("before")
	if err := c.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	check("after a crash")
	if err := c.Restart(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	check("after a restart")
}

// Shell and base types, their columns and their functions are there after a
// restart and a crash. The rows of pg_type are those of PostgreSQL 18.3.
func TestPort_BaseTypesRestart(t *testing.T) {
	c := userTypeCluster(t, "base_types")
	userTypeSteps(t, c, [][2]string{
		{`create schema bs`, ""},
		{`create type nosh (input = int4in, output = int4out)`, `type "nosh" does not exist`},
		{`create function wid_in(cstring) returns wid language internal immutable strict as 'int4in'`, ""}, // makes the shell
		{`create type wid`, `type "wid" already exists`},
		{`create function wid_out(wid) returns cstring language internal immutable strict as 'int4out'`, ""},
		{`create type wid (input = wid_in)`, "type output function must be specified"},
		{`create type wid (input = wid_out, output = wid_out)`, "function wid_out(cstring) does not exist"},
		{`create type wid (input = wid_in, output = wid_out, internallength = 3, passedbyvalue)`, "internal size 3 is invalid for passed-by-value type"},
		{`create type wid (input = wid_in, output = wid_out, like = int4, category = 'N', preferred = true, default = '42', delimiter = ';')`, ""},
		{`create type bs.va`, ""},
		{`create function va_in(cstring) returns bs.va language internal immutable strict as 'textin'`, ""},
		{`create function va_out(bs.va) returns cstring language internal immutable strict as 'textout'`, ""},
		{`create type bs.va (input = va_in, output = va_out)`, ""},
		{`alter type bs.va set (storage = extended)`, ""},
		{`alter type bs.va set (storage = plain)`, "cannot change type's storage to PLAIN"},
		{`create type sh`, ""},
		{`create table u (x wid, y wid[], z bs.va)`, ""},
		{`insert into u values ('12', '{1,2}', 'hello')`, ""},
	})
	wants := [][2]string{
		{`select x, y, z from u`, "12|{1,2}|hello"},
		{`select typname, typnamespace::regnamespace, typlen, typbyval, typtype, typcategory, typispreferred, typisdefined,
			typdelim, typinput, typoutput, typalign, typstorage, typdefault, typrelid, typarray <> 0
			from pg_type where typname in ('wid', 'va', 'sh', '_wid') order by typname`,
			"_wid|public|-1|f|b|A|f|t|;|array_in|array_out|i|x||0|f\n" +
				"sh|public|4|t|p|P|f|f|,|shell_in|shell_out|i|p||0|f\n" +
				"va|bs|-1|f|b|U|f|t|,|va_in|va_out|i|x||0|t\n" +
				"wid|public|4|t|b|N|t|t|;|wid_in|wid_out|i|p|42|0|t"},
		{`select attname, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'u'::regclass and attnum > 0 order by attnum`,
			"x|wid\ny|wid[]\nz|bs.va"},
	}
	userTypeRestarts(t, c, func(when string) { userTypeWant(t, c, when, wants) })
	userTypeSteps(t, c, [][2]string{
		{`drop function wid_in(cstring)`, "cannot drop function wid_in(cstring) because other objects depend on it"},
		{`drop type wid`, "cannot drop type wid because other objects depend on it"},
		{`drop schema bs`, "cannot drop schema bs because other objects depend on it"},
		{`drop type sh`, ""},
		{`drop schema bs cascade`, ""},
		{`drop type wid cascade`, ""},
	})
	userTypeWant(t, c, "drop", [][2]string{
		{`select count(*) from pg_type where typname in ('wid', '_wid', 'va', '_va', 'sh')`, "0"},
		{`select count(*) from pg_proc where proname in ('wid_in', 'wid_out', 'va_in', 'va_out')`, "0"},
		{`select count(*) from pg_attribute where attrelid = 'u'::regclass and attnum > 0 and not attisdropped`, "0"},
	})
}

// A type in a schema is still there after a restart, and goes with the schema.
func TestPort_TypeSchemaRestart(t *testing.T) {
	c := userTypeCluster(t, "type_schema")
	userTypeSteps(t, c, [][2]string{
		{`create schema ts`, ""},
		{`create type ts.en as enum ('a', 'b')`, ""},
		{`create type ts.co as (a int)`, ""},
		{`create type ts.no as ()`, ""},
		{`create type ra as range (subtype = int4)`, ""},
		{`create domain ts.dm as int`, ""},
		{`create domain ts.dn as int`, ""},
		{`create type ts.b2 as enum ('x')`, ""},
		{`create type en2 as enum ('x')`, ""},
		{`create table tt (a ts.b2, b ts.dn)`, ""},
		{`insert into tt values ('x', 1)`, ""},
		{`alter type ra set schema ts`, ""},
		{`alter type ts.b2 set schema public`, ""},
		{`alter domain ts.dn set schema public`, ""},
		{`alter type tt set schema ts`, "tt is a table's row type"},
		{`alter type en2 set schema nosuch`, `schema "nosuch" does not exist`},
		{`begin; alter type en2 set schema ts; alter domain dn set schema ts; rollback`, ""},
	})
	wants := [][2]string{
		{`select typname, typnamespace::regnamespace from pg_type
			where typname in ('en', '_en', 'co', '_co', 'no', '_no', 'ra', '_ra', 'ra_multirange', '_ra_multirange', 'multirange_of_ra') order by typname collate "C"`,
			"_co|ts\n_en|ts\n_no|ts\n_ra|ts\n_ra_multirange|public\nco|ts\nen|ts\nno|ts\nra|ts\nra_multirange|public"},
		{`select typname, typnamespace::regnamespace from pg_type where typname in ('dm', 'dn', '_dn', 'b2', '_b2', 'en2') order by typname collate "C"`,
			"_b2|public\n_dn|public\nb2|public\ndm|ts\ndn|public\nen2|public"},
		{`select a, b, format_type('b2'::regtype, null), format_type('dn'::regtype, null) from tt`, "x|1|b2|dn"},
		{`select relname, relnamespace::regnamespace from pg_class where relname in ('co', 'no') order by relname`, "co|ts\nno|ts"},
	}
	userTypeRestarts(t, c, func(when string) { userTypeWant(t, c, when, wants) })
	userTypeSteps(t, c, [][2]string{
		{`drop schema ts`, "cannot drop schema ts because other objects depend on it"},
		{`drop schema ts cascade`, ""},
	})
	userTypeWant(t, c, "drop", [][2]string{{wants[0][0], ""}, {wants[3][0], ""}, wants[2]})
}

// The constructors of a range type and its subtype_diff function belong to it after a
// restart, too.
func TestPort_RangeTypeRestart(t *testing.T) {
	c := userTypeCluster(t, "range_type")
	userTypeSteps(t, c, [][2]string{
		{`create schema rs; create function rs.di(text, text) returns float8 immutable language sql as 'select 1.0::float8'`, ""},
		{`create type rs.tr as range (subtype = text, multirange_type_name = rs.mtr, subtype_diff = rs.di, collation = "C")`, ""},
		{`create type rs.gone as range (subtype = int4); drop type rs.gone`, ""},
		{`create domain rs.dr as rs.tr`, ""},
		{`create table rs.t (a rs.tr, b rs.mtr, c rs.tr[], d rs.dr default rs.tr('d', 'e'))`, ""},
		{`insert into rs.t values (rs.tr('a', 'b'), rs.mtr(rs.tr('B', 'a'), rs.tr('x', 'y')), array[rs.tr('p', 'q', '[]')])`, ""},
		{`create view rs.v as select rs.mtr(a) + b as m, b @> 'a'::text as e from rs.t`, ""},
	})
	wants := [][2]string{
		{`select a, b, c, d, a = rs.tr('a', 'b') from rs.t`, `[a,b)|{[B,a),[x,y)}|{"[p,q]"}|[d,e)|t`},
		{`select * from rs.v`, "{[B,b),[x,y)}|f"},
		{`select rngsubdiff, rngcollation::regcollation from pg_range where rngtypid = 'rs.tr'::regtype`, `rs.di|"C"`},
		{`select proname, pronargs from pg_proc where pronamespace = 'rs'::regnamespace order by 1, 2`, "di|2\nmtr|0\nmtr|1\nmtr|1\ntr|2\ntr|3"},
		{`select attcollation from pg_attribute where attrelid = 'rs.t'::regclass and attname = 'd'`, "0"},
	}
	userTypeRestarts(t, c, func(when string) { userTypeWant(t, c, when, wants) })
	userTypeSteps(t, c, [][2]string{
		{`drop function rs.di`, "cannot drop function rs.di(text,text) because other objects depend on it"},
		{`drop function rs.tr(text, text)`, "cannot drop function rs.tr(text,text) because type rs.tr requires it"},
		{`drop type rs.mtr`, "cannot drop type rs.mtr because type rs.tr requires it"},
		{`drop type rs.tr cascade`, ""},
	})
	userTypeWant(t, c, "drop", [][2]string{{wants[3][0], "di|2"}})
}

// What uses a type follows its new name. It used to keep the old one: the
// columns became text with the next ALTER TABLE, and DROP TYPE took no notice
// of them.
func TestPort_RenameTypeInUse(t *testing.T) {
	c := userTypeCluster(t, "rename_type")
	userTypeSteps(t, c, [][2]string{
		{`create type en as enum ('a', 'b')`, ""},
		{`create type co as (a int, b en)`, ""},
		{`create domain dn as int check (value > 0)`, ""},
		{`create domain de as en default 'b'::en`, ""},
		{`create table t (a int, x en default 'a'::en, y co, p dn, q dn[],
			z en generated always as (case when a > 1 then 'b'::en else 'a'::en end) stored, check (x <> 'b'::en or a > 0))`, ""},
		{`create index ti on t (a) where x = 'a'::en`, ""},
		{`create view v as select a, x, 'b'::en as w from t`, ""},
		{`create function f(en) returns en language sql as 'select $1'`, ""},
		{`create function l(en, en) returns en language sql as 'select $2'; create aggregate ag(en) (sfunc = l, stype = en)`, ""},
		{`create table rt (a int); create table u (r rt, s rt[]); create function fr(rt) returns int language sql as 'select ($1).a'; create view vr as select r from u`, ""},
		{`insert into u values (row(1), array[row(2)::rt])`, ""},
		{`begin; alter table rt rename to rt9; rollback`, ""},
		{`alter table rt rename to rt2; alter table u add k int`, ""},
		{`begin; alter type en rename to other; alter domain dn rename to other2; rollback`, ""},
		{`insert into t values (1, 'a', '(1,a)', 1, '{2}')`, ""},
		{`alter type en rename to en2; alter type co rename to co2; alter domain dn rename to dn2`, ""},
		{`insert into t values (2, default, '(2,b)', 1, '{2}')`, ""},
		{`insert into t (a, x) values (-3, 'b')`, "t_check"},
		{`insert into t (a, p) values (3, -1)`, "dn_check"},
		{`alter table t add column n int`, ""},
	})
	wants := [][2]string{
		{`select a, x, (y).b, p, q, z from t order by a`, "1|a|a|1|{2}|a\n2|a|b|1|{2}|b"},
		{`select * from v order by a`, "1|a|b\n2|a|b"},
		{`select f('b')`, "b"},
		{`select ag(x order by a) from t`, "a"},
		{`select proargtypes::regtype[], prorettype::regtype from pg_proc where proname = 'f'`, "[0:0]={en2}|en2"},
		{`select attname, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 't'::regclass and attnum > 0 order by attnum`,
			"a|integer\nx|en2\ny|co2\np|dn2\nq|dn2[]\nz|en2\nn|integer"},
		{`select strpos(pg_get_viewdef('v'::regclass), '::en2') > 0`, "t"},
	}
	wants = append(wants, [][2]string{
		{`select (r).a, (s[1]).a, fr(r) from u`, "1|2|1"},
		{`select (r).a from vr`, "1"},
	}...)
	refused := [][2]string{
		{`drop table rt2`, "column r of table u depends on type rt2"},
		{`insert into t (a, x) values (-3, 'b')`, "t_check"},
		{`drop type en2`, "cannot drop type en2 because other objects depend on it"},
		{`drop type co2`, "cannot drop type co2 because other objects depend on it"},
		{`drop domain dn2`, "cannot drop type dn2 because other objects depend on it"},
	}
	userTypeRestarts(t, c, func(when string) {
		userTypeWant(t, c, when, wants)
		userTypeSteps(t, c, refused)
	})
}

// A column of a table's row type was text in pg_attribute, so after a restart
// its fields could not be selected, and those of a table in another schema than
// public never.
func TestPort_RowTypeColumns(t *testing.T) {
	c := userTypeCluster(t, "row_type_columns")
	userTypeSteps(t, c, [][2]string{
		{`create table t (a int, b text); create schema s; create table s.t (z int); create type co as (x int, y t)`, ""},
		{`create table x (c t, d t[], e co, g s.t, h s.t[]); insert into x values (row(1, 'a'), array[row(2, 'b')::t], row(3, row(4, 'c')), row(5), array[row(6)::s.t])`, ""},
		{`create view v as select t, g from t, x; create table z as select t from t; create materialized view m as select g from x`, ""},
		{`create table w (k int); alter table w add c t; alter table w add n text; alter table w alter n type s.t using null`, ""},
	})
	types := func(st string) string {
		return "m|g|" + st + "\nv|g|" + st + "\nv|t|t\nw|c|t\nw|k|integer\nw|n|" + st + "\nx|c|t\nx|d|t[]\nx|e|co\nx|g|" + st + "\nx|h|" + st + "[]\nz|t|t"
	}
	const attributes = `select attrelid::regclass, attname, atttypid::regtype from pg_attribute where attrelid::regclass::text in ('m', 'v', 'w', 'x', 'z') and attnum > 0 order by attrelid::regclass::text, 2`
	fields := [][2]string{
		{`select (c).b, (d[1]).a, ((e).y).b, (g).z, (h[1]).z from x`, "a|2|c|5|6"},
		{`select (g).z from m`, "5"},
	}
	userTypeRestarts(t, c, func(when string) { userTypeWant(t, c, when, append(fields, [2]string{attributes, types("s.t")})) })
	userTypeSteps(t, c, [][2]string{
		{`drop table s.t`, "column g of table x depends on type s.t"},
		{`alter table s.t rename to t2; alter table s.t2 set schema public; alter schema s rename to s2`, ""},
		{`drop table t`, "column c of table x depends on type t"},
	})
	userTypeRestarts(t, c, func(when string) { userTypeWant(t, c, when, append(fields, [2]string{attributes, types("t2")})) })
}

// The same composite type in several schemas is found in each of them, also
// after a restart.
func TestPort_CompositeTypeInTwoSchemas(t *testing.T) {
	c := userTypeCluster(t, "composite_two_schemas")
	userTypeSteps(t, c, [][2]string{
		{`create schema s; create type c as (a int, b text); create type s.c as (a int, b text); create table t (v c, w s.c); insert into t values (row(1, 'x'), row(2, 'y'))`, ""},
	})
	userTypeRestarts(t, c, func(when string) {
		userTypeWant(t, c, when, [][2]string{
			{`select row(1, 'x')::c, row(2, 'y')::s.c, '(3,z)'::public.c`, "(1,x)|(2,y)|(3,z)"},
			{`select (v).a, (w).b from t`, "1|y"},
		})
	})
}
