-- pg_get_viewdef of ROW values, variadic calls and unnamed subqueries
\set ECHO errors
create table t (a int, b text); create type nc as (x t);
create view v1 as select a, (select concat('b: ', b)) d from t;
create view v2 as select concat('b: ', b) d, concat(a, null, b) from t;
create view v3 as select row(i)::nc from t i;
create view v4 as select * from rows from (unnest(array[1,2], array['a']), generate_series(1,2)) with ordinality z(a,b,c);
create schema s; create view v5 as select t.a from t where exists (select 1 from t x where t.a = x.a);
create table u (a int, b text); alter table u set schema s; 
create view v6 as select u.a from s.u; alter table t rename to t2; alter table s.u rename to t2; 
create view v7 as select s.t2.a, public.t2.b from t2, s.t2 where public.t2.a = s.t2.a;
create view v8 as select * from (select 1 a) , (select 2 b), (values (3), (4));
create view v9 as select a from (select a from t2 union select 4);
create view va as select * from (select * from t2), t2 as unnamed_subquery where a = 1 for update of unnamed_subquery;
create table tx1 (x1 int, f2 int, f3 text); create table tt1 (f1 int, f2 int, f3 text);
create view vb as select * from tx1 where exists (select 1 from tt1 where tx1.x1 = tt1.f1);
create view vc as select * from tt1 where exists (select 1 from tx1 where tx1.x1 = tt1.f1);
create view vd as select * from tt1 a1 where exists (select 1 from tx1 where tx1.x1 = a1.f1);
alter table tx1 rename to a1; alter table tt1 rename to a2; alter table a1 rename to tt1; alter table tt1 rename x1 to y1;
alter table tt1 set schema s; alter table a2 rename to tt1;
create view ve as select * from s.tt1 where exists (select 1 from tt1 where s.tt1.y1 = tt1.f1);
create view vf as select s.tt1.* from s.tt1, tt1 where s.tt1.y1 = public.tt1.f1;
create view vg as select a.*, s.tt1.f2 q from s.tt1, tt1 a where s.tt1.y1 = a.f1;
\pset format unaligned
\pset tuples_only on

\echo
select '== '||relname||e'\n'||pg_get_viewdef(oid)||e'\n--\n'||pg_get_viewdef(oid,true) from pg_class where relkind in ('v','m') and relnamespace not in ('pg_catalog'::regnamespace,'information_schema'::regnamespace) order by relname collate "C";
