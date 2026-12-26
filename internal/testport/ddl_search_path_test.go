package testport

import (
	"database/sql"
	"testing"
)

// TestPort_DDLFollowsSearchPath: a statement that names a relation without its
// schema acts on the first one of the search path, also when public has one of
// the same name. The results are PostgreSQL 18.3's.
func TestPort_DDLFollowsSearchPath(t *testing.T) {
	c := newRewriteCluster(t, "ddl-search-path")
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runSessionSteps(t, db, []sessionStep{
		{session: "a", sql: `create schema s5;
			create table t(a int); insert into t values (1);
			create table s5.t(a int, b int); insert into s5.t values (5, 5);
			create sequence sq; create sequence s5.sq start 50;
			create view v as select 1 as p; create view s5.v as select 5 as p;
			create materialized view m as select 1 as p; create materialized view s5.m as select 5 as p;
			set search_path = s5, public`},
		{session: "a", sql: `alter table t add column c int default 7; select * from s5.t`, want: "5|5|7"},
		{session: "a", sql: `select * from public.t`, want: "1"},
		{session: "a", sql: `comment on table t is 's5'; comment on column t.a is 'a5';
			select obj_description('s5.t'::regclass), obj_description('public.t'::regclass), col_description('s5.t'::regclass, 1)`, want: "s5||a5"},
		{session: "a", sql: `create index on t(a); select schemaname, indexname from pg_indexes where tablename = 't'`, want: "s5|t_a_idx"},
		{session: "a", sql: `comment on index t_a_idx is 'i5'; select obj_description('s5.t_a_idx'::regclass)`, want: "i5"},
		{session: "a", sql: `alter sequence sq restart 70; select nextval('s5.sq'), nextval('public.sq')`, want: "70|1"},
		{session: "a", sql: `create table lk (like t); select count(*) from pg_attribute where attrelid = 's5.lk'::regclass and attnum > 0`, want: "3"},
		{session: "a", sql: `grant select on t to public; grant select (a) on t to public;
			select n.nspname, relacl is null from pg_class c join pg_namespace n on n.oid = relnamespace where relname = 't' order by 1`, want: "public|true s5|false"},
		{session: "a", sql: `create statistics st on a, b from t; select stxrelid = 's5.t'::regclass from pg_statistic_ext`, want: "true"},
		{session: "a", sql: `refresh materialized view m; create or replace view v as select 5 as p, 6 as q; select * from public.v`, want: "1"},
		{session: "a", sql: `drop view v; select * from v`, want: "1"},
		{session: "a", sql: `drop materialized view m; select * from m`, want: "1"},
		{session: "a", sql: `drop sequence sq; select nextval('sq')`, want: "2"},
		{session: "a", sql: `truncate t; select count(*) from public.t`, want: "1"},
		{session: "a", sql: `drop table t; select * from t`, want: "1"},
		{session: "a", sql: `drop table t; select * from t`, want: `ERROR: relation "t" does not exist`},
	})
}
