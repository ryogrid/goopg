-- The keys of a sort are columns of its input: named by the relation that has
-- them, or what computes them in parentheses.
create table r1 (a int, b int);
create table r2 (a int, b int);
explain (costs off, verbose) select a, tableoid from r1 order by tableoid, a + b;
explain (costs off, verbose) select r1.a, r1.tableoid from r1, r2 where r1.a = r2.a order by r2.tableoid, r1.a + r2.b;
explain (costs off) select r1, a from r1 order by r1, a;
explain (costs off) select x, y from (values (1, 2), (3, 4)) v(x, y) order by x + y, x;
explain (costs off) select sum(a) filter (where b > 1) from r1 group by b order by 1, b + 1;
explain (costs off) select distinct sum(a) / 10 s from r1 group by b order by 1;
explain (costs off) select * from (select a + b s from r1 offset 0) q order by s, s + 1;
explain (costs off) select a, sum(b) over (partition by a % 2 order by a + b) from r1 group by a, b order by a, 2;
