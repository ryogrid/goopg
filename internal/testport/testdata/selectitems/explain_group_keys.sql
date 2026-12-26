-- A repeated key groups once, and a merge or hash condition names the column that
-- its input returns.
create table egk_l1 (c1 int, c2 int, c3 text);
insert into egk_l1 select i, i % 3, 'x' || i % 4 from generate_series(1, 30) i; analyze egk_l1;
explain (verbose, costs off) select c2, c2 from egk_l1 where c2 > 0 group by 1, 2;
explain (verbose, costs off) select c2, c2 from egk_l1 where c2 > 0 group by 1, 2 order by sum(c1);
explain (verbose, costs off) select c2, c2 + 0, c2 from egk_l1 where c2 > 0 group by 1, 3 order by 1;
explain (verbose, costs off) select c1, c2, count(*) from egk_l1 where c1 = 6 group by c1, c2;
select c2, c2, count(*) from egk_l1 group by 1, 2 order by 1;
explain (verbose, costs off) select c2 from egk_l1 group by 1 having c2 < 2;
create table egk_m1 (c1 int, c2 int, c3 text);
create table egk_m2 (c1 int, c2 int, c3 text);
set enable_hashjoin = off; set enable_nestloop = off;
explain (verbose, costs off) select t1.c1, t2.c2 from egk_m1 t1 left join egk_m2 t2 on t1.c1 = t2.c1;
explain (verbose, costs off) select t1.c1, t2.c2 from egk_m1 t1 right join egk_m2 t2 on t1.c1 = t2.c1;
explain (verbose, costs off) select t1.c1, t2.c2 from (select * from egk_m1) t1 left join (select c1, c2, c3 from egk_m2) t2 on t1.c1 = t2.c1;
explain (verbose, costs off) select t1.c1, t2.c2 from (select * from egk_m1) t1 right join (select c1, c2, c3 from egk_m2) t2 on t1.c1 = t2.c1;
insert into egk_m1 select i, i, 'x' from generate_series(1, 1000) i; insert into egk_m2 select i, i, 'x' from generate_series(1, 10) i; analyze egk_m1; analyze egk_m2;
explain (verbose, costs off) select t1.c1, t2.c2 from (select * from egk_m1) t1 right join (select c1, c2, c3 from egk_m2) t2 on t1.c1 = t2.c1;
