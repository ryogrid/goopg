-- pg_get_viewdef of joins with USING, renamed columns and ORDER BY
\set ECHO errors
create table t (a int, b text, c int); create table u (a int, x int, c int); create table w (a int, z text); create table n (a numeric, k int);
create view v01 as select * from t join u using (a) join w using (a);
create view v02 as select * from t join u using (a, c);
create view v03 as select a, x from t full join u using (a) full join n using (a);
create view v04 as select * from (t join u using (a)) j;
create view v05 as select j.a, j.b, w.z from (t join w using (a)) j join w on j.a = w.a;
create view v06 as select t.a, u.a ua from t join u on t.a = u.a order by t.a;
create view v07 as select a, b from t order by a;
create view v08 as select t.a from t, u where exists (select 1 from w where w.a = t.a and u.x = 1);
create view v09 as select * from t natural join u;
create view v10 as select b from t group by b, a having a > 1;
create view v11 as select a from t where a between 1 and 2 and b = 'x' or c not between 2 and 3 and c not between symmetric 4 and 5;
create view v12 as select x.a from (select a, count(*) from t group by a) x(a, n) where n > 1;
create view v13 as with u as (select a from t) select * from u;
create view v14 as select a from t union select a from u order by a;
create view v15 as select t from t;
create view v16 as select a, b from t where not (a between 1 and 2);
create view v17 as select (select b from w where w.a = t.a limit 1), array[[a, c], [1, 2]], array[array[1.5], '{2}'] from t;
create view v18 as select a from t t1 join (u join w using (a)) using (a);
create view v19 as select a from t left join (u full join n using (a)) using (a);
create materialized view m1 as select a, count(*) n from t group by a with no data;
create view v20 as select m1.a, v07.b from m1, v07;
create view v21 as select a as c, c as a from t order by t.c, t.a;
create view v22 as select * from (select 1 as one, 'x' as two) s join (values (1, 2)) v(one, three) using (one);
create view v23 as select sum(x) over (partition by a order by c) from (select * from u where a > 1 order by c) as q;
alter table t rename a to a1; alter table u rename a to b; alter table t rename c to x; alter table w rename a to z1; alter table u add column a1 int; alter table t rename to t_new; alter table w rename to t; alter table n rename a to num; alter table n add column b int; alter view v07 rename to v7; alter view v06 rename column ua to renamed; alter table u rename x to "X y";
create schema s; alter table u set schema s; create table u (a int);
\pset format unaligned
\pset tuples_only on

\echo
select '== '||relname||e'\n'||pg_get_viewdef(oid)||e'\n--\n'||pg_get_viewdef(oid,true) from pg_class where relkind in ('v','m') and relnamespace not in ('pg_catalog'::regnamespace,'information_schema'::regnamespace) order by relname collate "C";
