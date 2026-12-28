-- A renamed label is in the bounds of the partitions, before and after another partition is added.
create type e as enum ('a', 'b', 'c'); create table t (k e, v int) partition by list (k);
create table ta partition of t for values in ('a'); create table tb partition of t for values in ('b'); insert into t values ('a', 1);
alter type e rename value 'a' to 'x'; insert into t values ('x', 1); select * from t where k = 'x'; explain (costs off) select * from t where k = 'x'; select pg_get_expr(relpartbound, oid) from pg_class where relispartition order by 1;
alter type e add value 'aa' before 'b'; create table taa partition of t for values in ('aa'); insert into t values ('aa', 7); select * from t where k = 'aa'; select * from t where k < 'b' order by k;
begin; alter type e rename value 'x' to 'y'; insert into t values ('y', 9); rollback; insert into t values ('x', 10); select tableoid::regclass, * from t order by v;
alter type e rename value 'b' to 'bb'; create table tz partition of t default; insert into t values ('bb', 11), ('c', 12); create table tb2 partition of t for values in ('bb');
select relname, pg_get_expr(relpartbound, oid) from pg_class where relispartition order by 1;
