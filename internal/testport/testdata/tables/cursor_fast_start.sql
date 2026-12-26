-- DECLARE CURSOR plans for the part of the rows that cursor_tuple_fraction says
create table o (k int primary key, c int, t text); create table l (k int, n int, q int, primary key (k, n));
insert into o select x, x % 5000, repeat('t', 20) from generate_series(1, 20000) x;
insert into l select x, n, x % 50 from generate_series(1, 20000) x, generate_series(1, 4) n;
create index on o (c);
vacuum analyze o; vacuum analyze l;
explain (costs off) select o.c, l.q from o join l using (k);
explain (costs off) declare x cursor for select o.c, l.q from o join l using (k);
explain (costs off) declare x cursor for select * from o order by c;
explain (costs off) declare x cursor for select c, count(*) from o group by c;
explain (costs off) declare x cursor for select k, sum(q) from l group by k having sum(q) > 190;
explain (costs off) declare x cursor for select distinct c from o;
explain (costs off) declare x cursor for select * from o where c < 300;
explain (costs off) declare x cursor for select * from o order by c limit 19000;
explain (costs off) declare x cursor for select count(*) from o join l using (k);
set cursor_tuple_fraction = 1;
explain (costs off) declare x cursor for select o.c, l.q from o join l using (k);
explain (costs off) declare x cursor for select * from o order by c;
set cursor_tuple_fraction = 0;
explain (costs off) declare x cursor for select * from o order by c;
reset cursor_tuple_fraction;
-- no workers
set min_parallel_table_scan_size = 0; set parallel_setup_cost = 0; set parallel_tuple_cost = 0;
explain (costs off) declare x cursor for select sum(q) from l;
begin; declare x cursor for select c, k from o order by c, k; fetch 3 from x; move 19000 in x; fetch 2 from x; commit;
drop table o, l;
