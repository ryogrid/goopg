-- Partitions are found by values of a type that got another name, also when there is a new type of the old one.
create type md as enum ('x', 'y');
create table t (m md, i int) partition by list (m);
create table t1 partition of t for values in ('x');
create table t2 partition of t for values in ('y');
insert into t values ('x', 1), ('y', 2);
explain (costs off) select * from t where m = 'x';
alter type md rename to md2;
explain (costs off) select * from t where m = 'x';
create type md as enum ('y', 'x');
insert into t values ('y', 3) returning tableoid::regclass, *;
explain (costs off) select * from t where m = 'x';
create schema s2;
alter type md2 set schema s2;
insert into t values ('x', 4) returning tableoid::regclass, *;
\restart
select tableoid::regclass, * from t order by i;
