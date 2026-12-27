-- the columns of an index behind an = ANY array: equalities, further arrays, a range
set max_parallel_workers_per_gather = 0;
create table ac(a int, k int, b int, t text);
insert into ac select i % 50, i / 50, i, 'x' || i from generate_series(1, 100000) i;
create index ac_akb on ac(a, k, b);
vacuum analyze ac;
explain (costs off) select * from ac where k = 7 and a in (3, 4);
select * from ac where k = 7 and a in (3, 4) order by b;
explain (costs off) select * from ac where a = 7 and k in (3, 4) and b > 5;
select * from ac where a = 7 and k in (3, 4) and b > 160 order by b;
explain (costs off) select * from ac where a = 7 and k in (3, 4) and b = 157;
select * from ac where a = 7 and k in (3, 4) and b = 157;
explain (costs off) select * from ac where a in (7, 8) and k in (3, 4);
select * from ac where a in (8, 7, 7, null) and k in (4, 3, 4) order by b;
explain (costs off) select * from ac where a in (7, 8) and k in (3, 4) and b = 157;
select * from ac where a in (7, 8) and k in (3, 4) and b = 157;
explain (costs off) select * from ac where a in (7, 8) and k in (3, 4) and b between 158 and 207;
select * from ac where a in (7, 8) and k in (3, 4) and b between 158 and 207 order by b;
explain (costs off) select a, k from ac where a in (7, 8) and k = 3;
select a, k from ac where a in (7, 8) and k = 3;
explain (costs off) select a, k, b from ac where a in (8, 7) and k in (4, 3) order by a, k, b;
select a, k, b from ac where a in (8, 7) and k in (4, 3) order by a, k, b;
explain (costs off) select a, k from ac where a in (7, 8) and k in (3, 4, 5) and k > 3;
select a, k from ac where a in (7, 8) and k in (3, 4, 5) and k > 3;
explain (costs off) select a, k from ac where a in (7, 8) and k in (3, 4, 5) and k > 9;
select a, k from ac where a in (7, 8) and k in (3, 4, 5) and k > 9;
select a, k from ac where a in (7, 8) and k = null;
-- the estimates and costs
create table ae as select a, k, b from ac where b <= 20000;
create index ae_i on ae(a, k, b);
vacuum analyze ae;
explain select a, k, b from ae where a in (1, 2) and k in (1, 2) and b = 51;
explain select a, k, b from ae where a in (1, 2) and k = 7;
explain select a, k, b from ae where a in (1, 2, 3) and k in (1, 2, 3, 4) and b between 20 and 160;
explain select a, k, b from ae where a = 3 and k in (1, 2) and b > 60;
-- more combinations than are made
select format('select count(*), sum(b) from ae where a in (%1$s) and k in (%1$s)', string_agg(i::text, ',')) from generate_series(1, 200) i \gexec
-- parameters
prepare p1(int[], int) as select a, k, b from ac where a = any ($1) and k = $2;
set plan_cache_mode = force_generic_plan;
explain (costs off) execute p1('{7,8}', 3);
execute p1('{8,7,8}', 3);
execute p1('{}', 3);
execute p1('{8,7}', null);
execute p1(null, 3);
prepare p2(int[], int[]) as select a, k, b from ac where a = any ($1) and k = any ($2);
execute p2('{8,7,8}', '{4,3}');
prepare p3(int, int, int) as select a, k, b from ac where a in ($1, $2) and k in ($2, $3);
explain (costs off) execute p3(3, 4, 5);
execute p3(3, 4, 5);
deallocate all;
reset plan_cache_mode;
-- data changes
begin;
explain (costs off) update ac set t = 'new' where a in (7, 8) and k = 3;
update ac set t = 'new' where a in (7, 8) and k = 3 returning *;
delete from ac where a in (7, 8) and k in (3, 4) and b > 157 returning *;
select * from ac where a in (7, 8) and k in (3, 4) for update;
rollback;
-- descending columns and NULLs
create table ad(a int, k text, b int);
insert into ad select i % 40, 'k' || i % 25, nullif(i % 100, 0) from generate_series(1, 20000) i;
insert into ad select null, 'k1', i from generate_series(1, 100) i;
create index ad_i on ad(a desc, k desc nulls last, b);
vacuum analyze ad;
explain (costs off) select a, k, b from ad where a in (1, 2) and k in ('k1', 'k2', 'k22') and b < 45;
select a, k, b, count(*) from ad where a in (1, 2) and k in ('k1', 'k2', 'k22') and b < 45 group by 1, 2, 3 order by 1, 2, 3;
select count(*) from ad where a in (0, 20) and k in ('k0', 'k2', 'k22') and b is null;
explain (costs off) select distinct a, k from ad where a in (1, 2) and k in ('k1', 'k2', 'k22') order by a desc, k desc nulls last;
select distinct a, k from ad where a in (1, 2) and k in ('k1', 'k2', 'k22') order by a desc, k desc nulls last;
-- an expression behind the array
create index ad_e on ad(b, (a + 1));
analyze ad;
explain (costs off) select * from ad where b in (3, 4) and a + 1 = 4;
select a, k, b, count(*) from ad where b in (3, 4) and a + 1 = 4 group by 1, 2, 3 order by 1, 2, 3;
-- partitions
create table ap(a int, k int, b int) partition by range (k);
create table ap1 partition of ap for values from (0) to (500);
create table ap2 partition of ap for values from (500) to (1001);
insert into ap select i % 100, i % 1000, i from generate_series(1, 40000) i;
create index on ap(a, k);
vacuum analyze ap;
explain (costs off) select * from ap where a in (7, 8) and k in (307, 508);
select a, k, count(*) from ap where a in (7, 8) and k in (307, 508) group by 1, 2 order by 1, 2;
drop table ac, ad, ae, ap;
