-- A key that is twice in ORDER BY counts once, as for RANGE with an offset.
create table wro (i int, j int);
insert into wro select g / 2, g from generate_series(1, 6) g;
select i, j, sum(j) over (order by i, i range between 1 preceding and current row) from wro order by j;
select i, j, sum(j) over (order by i + 1, i + 1 desc range between 1 preceding and 1 following) from wro order by j;
select i, j, sum(j) over (w range between 1 preceding and current row) from wro window w as (order by i desc, i) order by j;
select i, j, sum(j) over (order by i, wro.i range between 1 preceding and current row) from wro order by j;
select sum(j) over (order by i, j range between 1 preceding and current row) from wro;
select sum(j) over (range between 1 preceding and current row) from wro;
explain (costs off) select sum(j) over (order by i, i range between 1 preceding and current row) from wro;
drop table wro;
