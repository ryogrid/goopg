-- The join of l3 and o3 is made here, in the order of lk, which the others do not return.
-- shard 1
create table w.o1 (ok int);
create table w.o2 (ok int);
create table w.o3 (ok int);
create table w.l1 (lk int, q int, m text);
create table w.l2 (lk int, q int, m text);
insert into w.o1 select g * 3 from generate_series(0, 4) g;
insert into w.o2 select g * 3 + 1 from generate_series(0, 4) g;
insert into w.o3 select g * 3 + 2 from generate_series(0, 4) g;
insert into w.l1 select g % 5 * 3, nullif(g % 7, 1), g % 3 from generate_series(1, 15) g;
insert into w.l2 select g % 5 * 3 + 1, nullif(g % 7, 1), g % 3 from generate_series(1, 15) g;
-- shard 2
create table w.l3 (lk int, q int, m text);
insert into w.l3 select g % 5 * 3 + 2, nullif(g % 7, 1), g % 3 from generate_series(1, 15) g;
-- coordinator
set search_path = w;
set enable_partitionwise_join = on;
create table o (ok int) partition by list (ok);
create table l (lk int, q int, m text) partition by list (lk);
create foreign table o1 partition of o for values in (0, 3, 6, 9, 12) server s1;
create foreign table o2 partition of o for values in (1, 4, 7, 10, 13) server s1;
create foreign table o3 partition of o for values in (2, 5, 8, 11, 14) server s1;
create foreign table l1 partition of l for values in (0, 3, 6, 9, 12) server s1;
create foreign table l2 partition of l for values in (1, 4, 7, 10, 13) server s1;
create foreign table l3 partition of l for values in (2, 5, 8, 11, 14) server s2;
alter server s1 options (set use_remote_estimate 'true');
analyze o;
analyze l;
select distinct ok from o, l where ok = lk and q is null order by 1 desc nulls last /*ordered*/;
select distinct ok from o, l where ok = lk and q is null and m = '1' order by 1 desc nulls last /*ordered*/;
select distinct ok from o, l where ok = lk and q < 3 and m = '1' order by 1 /*ordered*/;
select ok, count(*) from o, l where ok = lk and q is null group by ok order by 1 desc limit 3 /*ordered*/;
