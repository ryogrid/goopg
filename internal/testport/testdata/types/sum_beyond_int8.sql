-- sum and avg of int8 are computed as numeric; money has the range of int8.
create table s8 (g int, x int8, m money);
insert into s8 values (1, 9223372036854775807, '92233720368547758.07'), (1, 1, '0.01'),
  (2, -9223372036854775808, '-92233720368547758.08'), (2, -9223372036854775808, '-1');
select sum(x), avg(x) from s8;
select g, sum(x), avg(x) from s8 group by g order by g;
select g, sum(x) over (order by x), avg(x) over (partition by g) from s8 order by x, g;
select sum(m) from s8 where x < 0;
select sum(m) from s8 where x > 0;
insert into s8 select 3, 9223372036854775807 - i, null from generate_series(1, 20000) i;
analyze s8;
set parallel_setup_cost = 0;
set parallel_tuple_cost = 0;
set min_parallel_table_scan_size = 0;
select sum(x), avg(x) from s8;
select g, sum(x), avg(x) from s8 group by g order by g;
