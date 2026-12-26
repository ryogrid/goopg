-- ORDER BY on the result of a grouping or a DISTINCT over a join: every key counts.
create table x (k int, s int); create table y (k int, w int);
insert into x select i % 5, i % 3 from generate_series(1, 60) i; insert into y select i % 5, i % 7 from generate_series(1, 60) i;
analyze x, y;
\echo S1
select x.s, x.k, count(*), y.w from x join y on x.k = y.k group by grouping sets ((x.s, x.k, y.w), (x.s)) order by 1, 4, 3, 2 limit 12;
\echo S2
select x.s, y.w, count(*) from x join y on x.k = y.k group by x.s, y.w order by 1, 3, 2;
\echo S3
select x.s, y.w, count(*) from x join y on x.k = y.k group by x.s, y.w having count(*) > 1 order by 1, 3 desc, 2 limit 9;
\echo S4
select s, w, c from (select x.s, y.w, count(*) as c from x join y on x.k = y.k group by x.s, y.w offset 0) q order by s, c, w;
\echo S5
select distinct x.s, y.w, x.s + y.w as c from x join y on x.k = y.k order by 1, 3, 2;
\echo S6
select x.k, y.k, count(*) from x join y on x.k = y.k group by grouping sets ((x.k, y.k), (x.k), (y.k), ()) order by 1, 2, 3;
\echo S7
select x.s, x.k, y.k, count(*) from x join y on x.k = y.k group by cube (x.s, x.k, y.k) order by 1, 2, 3, 4;
\echo S8
select x.s, y.w, sum(count(*)) over (partition by x.s) from x join y on x.k = y.k group by x.s, y.w order by 1, 3, 2;
\echo S9
select x.k, max(y.w), count(*) from x join y on x.k = y.k group by x.k order by 2, 3, 1;
\echo S10
select max(x.s), y.w, count(*) from x join y on x.k = y.k group by y.w, y.w % 2 order by 1, 3, 2;
\echo S11
with q as (select x.s, y.w, count(*) as c from x join y on x.k = y.k group by x.s, y.w) select w, s, c from q order by w, c, s;
\echo S12
select x.s, y.w, row_number() over (order by x.s, y.w) as c from x join y on x.k = y.k group by x.s, y.w order by 1, 3 desc;
\echo L1
select s, w, c from (select x.s, y.w, count(*) as c from x join y on x.k = y.k group by x.s, y.w) q order by s, c, w limit 4;
\echo L2
select x.s, x.k, y.k, count(*) from x join y on x.k = y.k group by cube (x.s, x.k, y.k) order by 1, 2, 3, 4 limit 3;
\echo L3
create view v as select x.s, y.w, count(*) as c from x join y on x.k = y.k group by x.s, y.w; select * from v order by s, c, w limit 4;
\echo L4
select s, w, c from (select distinct x.s, y.w, (x.s * 7 + y.w * 3) % 5 as c from x join y on x.k = y.k) q order by s, c, w limit 4;
\echo L5
select s, w, c, d from (select x.s, y.w, count(*) as c, sum(x.k) as d from x join y on x.k = y.k and x.s = y.w group by x.s, y.w) q order by s, c, d limit 4;
