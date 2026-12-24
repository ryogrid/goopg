-- The members of a partitionwise join are closed one after the other. What an
-- aggregate keeps of their rows must outlive them.
create table kj1 (b int, c text) partition by list (c);
create table kj1_a partition of kj1 for values in ('0000');
create table kj1_b partition of kj1 default;
create table kj2 (b int, c text) partition by list (c);
create table kj2_a partition of kj2 for values in ('0000');
create table kj2_b partition of kj2 default;
insert into kj1 select i, to_char(i % 12, 'FM0000') from generate_series(0, 599, 2) i;
insert into kj2 select i, to_char(i % 12, 'FM0000') from generate_series(0, 599, 3) i;
analyze kj1;
analyze kj2;
create function kj_keep(text, text) returns text language sql immutable as 'select coalesce($1, $2)';
create aggregate kj_first(text) (sfunc = kj_keep, stype = text);
set max_parallel_workers_per_gather = 0;
set enable_partitionwise_join = on;
-- a grouping column that is equal to another one
select t2.c, count(*) from kj1 t1, kj2 t2 where t1.b = t2.b and t1.c = t2.c group by t1.c, t2.c order by 1;
set enable_hashagg = off;
select t2.c, count(*) from kj1 t1, kj2 t2 where t1.b = t2.b and t1.c = t2.c group by t1.c, t2.c order by 1;
reset enable_hashagg;
-- the inputs of ordered-set aggregates and the states of user-defined ones
select mode() within group (order by t2.c), percentile_disc(0) within group (order by t2.c),
       percentile_disc(1) within group (order by t1.c)
  from kj1 t1, kj2 t2 where t1.b = t2.b and t1.c = t2.c;
select kj_first(t1.c) is not null, length(kj_first(t1.c)), length(kj_first(t2.c))
  from kj1 t1, kj2 t2 where t1.b = t2.b and t1.c = t2.c;
drop aggregate kj_first(text);
drop function kj_keep(text, text);
drop table kj1, kj2;
