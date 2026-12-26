package testport

import "testing"

// What is of a user-defined type stays of it when the type or its schema gets
// another name: the defaults and constraints of a domain apply at once, after
// ROLLBACK and after a restart. The results are those of PostgreSQL 18.3.
func TestPort_TypeReferencesFollowRename(t *testing.T) {
	c := userTypeCluster(t, "type_references")
	userTypeSteps(t, c, [][2]string{
		{`create schema a; create schema b`, ""},
		{`create domain a.d as int default 7 check (value > 0); create domain b.d as int default -7 check (value < 0)`, ""},
		{`create domain a.dd as a.d check (value < 100); create domain a.da as a.d[]`, ""},
		{`create type a.mood as enum ('x', 'y'); create type a.ct as (i a.d, j b.d, m a.mood, l a.d[])`, ""},
		{`create table t (k int, x a.d, y a.dd, z a.d[], w a.da, c a.ct, v b.d, m a.mood default 'x'::a.mood,
			constraint kd check (k::a.d <> 50), constraint mc check (m <> 'y'::a.mood))`, ""},
		{`create index on t (k) where m = 'x'::a.mood`, ""},
		{`create view vw as select k::a.d as kd, 'y'::a.mood as lit from t`, ""},
		{`create function f(p a.d default 3) returns a.dd language sql as 'select p + 1'`, ""},
		{`create function g(p a.mood default 'y'::a.mood) returns a.mood language sql as 'select p'`, ""},
		{`create function tf() returns trigger language plpgsql as 'begin new.k := new.k + 1; return new; end'`, ""},
		{`create trigger tr before insert on t for each row when (new.m = 'x'::a.mood and new.k = 90) execute function tf()`, ""},
	})
	kept := func(when, d, dd, da, mood string) {
		t.Helper()
		userTypeSteps(t, c, [][2]string{
			{`insert into t (k, x) values (1, -1)`, "value for domain " + d + ` violates check constraint "d_check"`},
			{`insert into t (k, y) values (1, -1)`, "value for domain " + dd + ` violates check constraint "d_check"`},
			{`insert into t (k, y) values (1, 100)`, "value for domain " + dd + ` violates check constraint "dd_check"`},
			{`insert into t (k, z) values (1, '{1,-1}')`, "value for domain " + d + ` violates check constraint "d_check"`},
			{`insert into t (k, w) values (1, '{1,-1}')`, "value for domain " + d + ` violates check constraint "d_check"`},
			{`insert into t (k, w) values (1, array[1, -1])`, "value for domain " + d + ` violates check constraint "d_check"`},
			{`insert into t (k, c) values (1, row(-1, -1, 'x', null))`, "value for domain " + d + ` violates check constraint "d_check"`},
			{`insert into t (k, c) values (1, row(1, 1, 'x', null))`, `value for domain b.d violates check constraint "d_check"`},
			{`insert into t (k, c) values (1, row(1, -1, 'n', null))`, "invalid input value for enum"},
			{`insert into t (k, c) values (1, row(1, -1, 'x', '{-1}'))`, "value for domain " + d + ` violates check constraint "d_check"`},
			{`insert into t (k, v) values (1, 1)`, `value for domain b.d violates check constraint "d_check"`},
			{`insert into t (k) values (-1)`, "value for domain " + d + ` violates check constraint "d_check"`},
			{`insert into t (k) values (50)`, `violates check constraint "kd"`},
			{`insert into t (k, m) values (1, 'y')`, `violates check constraint "mc"`},
			{`select f(-1)`, "value for domain " + d + ` violates check constraint "d_check"`},
			{`select f(99)`, "value for domain " + dd + ` violates check constraint "dd_check"`},
			{`truncate t; insert into t (k) values (90)`, ""},
		})
		userTypeWant(t, c, when, [][2]string{
			{`select k, x, y, v, m from t`, "91|7|7|-7|x"},
			{`select kd, lit from vw`, "91|y"},
			{`select f(), g(), pg_typeof(f()), pg_typeof(g())`, "4|y|" + dd + "|" + mood},
			{`select attname, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 't'::regclass and attnum in (2, 3, 4, 5, 7) order by attnum`,
				"x|" + d + "\ny|" + dd + "\nz|" + d + "[]\nw|" + da + "\nv|b.d"},
			{`select format_type(atttypid, atttypmod) from pg_attribute join pg_class r on r.oid = attrelid where relname like 'ct%' order by attnum`,
				d + "\nb.d\n" + mood + "\n" + d + "[]"},
			{`select oid::regprocedure from pg_proc where proname in ('f', 'g') order by proname`, "f(" + d + ")\ng(" + mood + ")"},
		})
	}
	kept("created", "a.d", "a.dd", "a.da", "a.mood")
	userTypeSteps(t, c, [][2]string{
		{`begin; alter schema a rename to z; insert into t (k, x) values (1, -1)`, `value for domain z.d violates check constraint "d_check"`},
		{`begin; alter schema a rename to z; alter domain z.d rename to d2; alter type z.mood set schema public; rollback`, ""},
	})
	kept("rolled back", "a.d", "a.dd", "a.da", "a.mood")
	userTypeSteps(t, c, [][2]string{{`alter schema a rename to s`, ""}})
	userTypeRestarts(t, c, func(when string) { kept("schema renamed, "+when, "s.d", "s.dd", "s.da", "s.mood") })
	userTypeSteps(t, c, [][2]string{
		{`alter domain s.d rename to d2; alter domain s.dd rename to dd2; alter type s.mood rename to mo; alter type s.ct rename to ct2`, ""},
	})
	userTypeRestarts(t, c, func(when string) { kept("types renamed, "+when, "s.d2", "s.dd2", "s.da", "s.mo") })
	userTypeSteps(t, c, [][2]string{
		{`alter domain s.d2 set schema public; alter domain s.da set schema b; alter type s.mo set schema b; alter type s.ct2 set schema b`, ""},
	})
	userTypeRestarts(t, c, func(when string) { kept("types moved, "+when, "d2", "s.dd2", "b.da", "b.mo") })
}

// The type of a parameter or result is the one named, though another schema has
// one of the same name.
func TestPort_RoutineTypesBySchema(t *testing.T) {
	c := userTypeCluster(t, "routine_types")
	userTypeSteps(t, c, [][2]string{
		{`create schema a; create schema b; create domain a.d as int check (value > 0); create domain b.d as int check (value < 0)`, ""},
		{`create table rt (x text); create table a.rt (i int, j int)`, ""},
		{`create function rs() returns setof a.rt language sql as 'select 1, 2'`, ""},
		{`create function ri(p a.rt) returns int language sql as 'select p.j'`, ""},
		{`create function fd(x a.d, y b.d) returns b.d language sql as 'select x * y'`, ""},
		{`create function fo(out x a.d, out y b.d) language plpgsql as 'begin x := 1; y := 1; end'`, ""},
	})
	userTypeRestarts(t, c, func(when string) {
		userTypeWant(t, c, when, [][2]string{
			{`select * from rs()`, "1|2"},
			{`select ri(row(5, 6))`, "6"},
			{`select fd(1, -1)`, "-1"},
			{`select oid::regprocedure, prorettype::regtype from pg_proc where proname in ('rs', 'ri', 'fd') order by proname`, "fd(a.d,b.d)|b.d\nri(a.rt)|integer\nrs()|a.rt"},
		})
		userTypeSteps(t, c, [][2]string{
			{`select fd(-1, -1)`, `value for domain a.d violates check constraint "d_check"`},
			{`select fd(1, 1)`, `value for domain b.d violates check constraint "d_check"`},
			{`select fo()`, `value for domain b.d violates check constraint "d_check"`},
		})
	})
}
