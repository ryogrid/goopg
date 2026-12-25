-- Groups that do not fit in hash_mem go through files.
create table g(a int, n numeric, t text, f float8, d date, j jsonb, wide text);
insert into g select i%9000, (i%7000)/case when i%7000=6999 then 4 else 1 end::numeric, 't'||i%5000, i%11, date '2020-01-01'+i%50, jsonb_build_object('a',i%30), repeat('w', i%100) from generate_series(1,60000) i;
insert into g select null, null, null, null, null, null, null from generate_series(1,5); insert into g values (1,'NaN',''), (2,'NaN','{1}'), (3, 5.00, 't1'), (4, 5.0, 't1');
analyze g;
set work_mem='64kB'; set enable_sort=off; set max_parallel_workers_per_gather=0;
explain (costs off) select a, count(*) from g group by a;
select count(*), sum(c), sum(s), min(a), max(a), md5(string_agg(coalesce(a::text,'-')||c||coalesce(s::text,'-'), ',' order by a)) from (select a, count(*) c, sum(n) s from g where n <> 'NaN' or n is null group by a offset 0) x;
select count(*), md5(string_agg(coalesce(n::text,'-')||c||coalesce(m,'-')||coalesce(v::text,'-'), ',' order by n, c)) from (select n, count(*) c, max(t) m, avg(a) v from g where a > 5 or a is null group by n offset 0) x;
select count(*), md5(string_agg(coalesce(t,'-')||c||coalesce(m::text,'-')||coalesce(l,'-')||coalesce(array_to_string(r,'/'),'-'), ',' order by t)) from (select t, count(distinct a) c, sum(f) m, string_agg(n::text, ';' order by a, n, wide) l, array_agg(d order by d, a) r from g group by t offset 0) x;
select count(*), md5(string_agg(x::text, ',' order by x::text)) from (select a, t, d, j, count(*) filter (where f > 3) c, bool_or(f=2) b, max(length(wide)), percentile_disc(0.5) within group (order by f), round(stddev(n),4) from g where n <> 'NaN' group by a, t, d, j offset 0) x;
select count(*), sum(c) from (select t||a k, count(*) c from g group by 1 having count(*) > 1 offset 0) x;
select count(*) from (select distinct a, t from g offset 0) x;
select count(*), md5(string_agg(x::text, ',' order by x::text)) from (select t, (select count(*) from generate_series(1, min(g.a)%5)), max(g::text) from g group by t offset 0) x;
prepare p(int) as select count(*), sum(s) from (select a, sum(f*$1) s from g group by a offset 0) x; execute p(2); execute p(3);
select l.x, (select count(*) from (select a from g where g.a % l.x = 0 group by a offset 0) y) from (values (1),(2),(3)) l(x);
select count(*) from (select a from g group by a limit 3) x;
drop table g;
