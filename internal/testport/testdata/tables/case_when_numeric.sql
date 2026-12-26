-- CASE x WHEN n with a numeric x compares numerics
create table cw (i int, q int, n numeric(8,2), b bigint); insert into cw select x % 40, x * 13 % 21 - 10, x % 5 - 2, x % 3 from generate_series(1, 400) x;
analyze cw;
explain (verbose, costs off) select case n when 0 then 1 when -1 then 2 when 2.0 then 3 when i then 4 when b then 5 else 6 end from cw;
select case n when 0 then 'zero' when -1 then 'minus' when 2.0 then 'two' when i then 'i' when b then 'b' else 'none' end c, count(*) from cw group by 1 order by 1;
set enable_sort = off;
explain (verbose, costs off) select i, stddev_samp(q) from cw group by i having case avg(q) when 0 then 0 else stddev_samp(q) / avg(q) end > 1;
select i, stddev_samp(q), avg(q), case avg(q) when 0 then null else stddev_samp(q) / avg(q) end cov from cw group by i having case avg(q) when 0 then 0 else stddev_samp(q) / avg(q) end > 1 order by i;
select i from cw group by i having case avg(q) when 0 then 1 when 1 then 2 else 0 end > 0 order by i;
select case 1 when 1.0 then 'same' end, case 1.0 when 1 then 'same' end, case 'a' when 'a' then 1 end;
-- a grouped subquery without columns
select count(*) from (select from cw group by i) z;
select count(*) from (select from cw group by i having count(*) > 5) z;
drop table cw;
