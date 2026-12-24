-- Joins of partitioned tables partition by partition: every join type, more than
-- two tables, and what must not be joined that way.
create table a (id int, v int, t text) partition by range (id);
create table a1 partition of a for values from (0) to (100);
create table a2 (t text, id int, v int);
alter table a attach partition a2 for values from (100) to (200);
create table b (id int, w int) partition by range (id);
create table b1 partition of b for values from (0) to (100);
create table b2 partition of b for values from (100) to (200);
insert into a select g, g % 7, 't' || g from generate_series(0, 199) g;
insert into b select g, g % 5 from generate_series(0, 199, 2) g;
insert into b select g, g % 5 from generate_series(100, 199, 2) g;
insert into b select g, 9 from generate_series(0, 99, 5) g;
insert into b select g, 4 from generate_series(100, 130) g;
-- unique in one partition only: the other has every key twice
delete from b1 where w = 9;
create unique index on b1 (id);
create unique index on a1 (id);
analyze a, b;
set enable_partitionwise_join = on;
explain (costs off) select * from a left join b on a.id = b.id and b.w > 1 where a.v = 3;
explain (costs off) select a.v from a where exists (select 1 from b where b.id = a.id and b.w = 2);
explain (costs off) select a.v from a where not exists (select 1 from b where b.id = a.id and b.w = 2);
explain (costs off) select count(*) from a full join b on a.id = b.id;
-- the row of a table needs all its columns
explain (costs off) select a, b.w from a join b on a.id = b.id where a.v = 3;
-- values, with every method
create function vals() returns table (n int, c bigint, s bigint) language sql as $$
  select 1, count(*), sum(a.v + b.w) from a join b on a.id = b.id
  union all select 2, count(*), sum(coalesce(b.w, 100) + a.v) from a left join b on a.id = b.id and b.w > 1
  union all select 3, count(*), sum(coalesce(b.w, 100) + coalesce(a.v, 1000)) from (select * from a where v < 4) a full join b on a.id = b.id
  union all select 4, count(*), sum(a.id) from a where exists (select 1 from b where b.id = a.id)
  union all select 5, count(*), sum(a.id) from a where not exists (select 1 from b where b.id = a.id and b.w > 1)
  union all select 6, count(*), sum(a.v + b.w + c.v) from a join b on a.id = b.id join a c on c.id = b.id
  union all select 7, count(*), sum(a.v + coalesce(b.w, 50) + coalesce(c.v, 7)) from a left join b on a.id = b.id and b.w = 1 left join a c on c.id = b.id
  union all select 8, count(*), sum(b.w) from b where b.id in (select a.id from a where a.v = 2)
  union all select 9, count(*), sum(length(a.t)) from a join b on a.id = b.id and a.v < b.w
$$;
select * from vals() order by n;
set enable_hashjoin = off;
select * from vals() order by n;
set enable_mergejoin = off;
select * from vals() order by n;
reset enable_hashjoin;
reset enable_mergejoin;
select a.tableoid::regclass, b.tableoid::regclass, count(*) from a left join b on a.id = b.id and b.w = 1 group by 1, 2 order by 1, 2;
select a.id, b.w, c.t from a join b on a.id = b.id join a c on c.id = b.id order by a.id desc, b.w limit 5;
