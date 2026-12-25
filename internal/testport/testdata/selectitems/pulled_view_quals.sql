-- a condition that moved into a view is kept when the view is pulled up, once the outer join has become an inner one
create table t1(k int, v int, w int); insert into t1 values (3,1,1),(4,2,2),(5,null,null),(6,3,3);
create table t2(k int, v int, w int); insert into t2 values (3,1,1),(4,null,null),(5,2,1),(6,3,2);
create view v2 as select k, v, w from t2 where w is not null; create view w2(a, b, c) as select k, v, w from t2;
create view vj as select t2.k, t1.v from t1 join t2 on t1.k = t2.k;
select x.k, y.k, y.v from t1 x left join v2 y on x.k = y.k where y.v is null and x.w = y.v order by 1, 2;
select x.k, y.k, y.v from t1 x left join v2 y on x.k = y.k where y.v > 1 order by 1, 2;
select x.k, y.k, y.v from t1 x left join v2 y on x.k = y.k where y.v in (1, 2) and x.w = y.w order by 1, 2;
select x.k, y.k, y.v from t1 x left join v2 y on x.k = y.k where y.v <> 3 and y.w = 1 order by 1, 2;
select x.k, y.a, y.b from t1 x left join w2 y on x.k = y.a where y.b is null and y.c is null and x.v = y.a - 2 order by 1, 2;
select x.k, z, m from t1 x left join w2 y(z, m) on x.k = z where m is null and z > 3 order by 1, 2;
select x.k, y.k, y.v from v2 y right join t1 x on x.k = y.k where y.v < 3 order by 1, 2;
select x.k, y.k, y.v from v2 y full join t1 x on x.k = y.k where y.v < 3 and x.v < 3 order by 1, 2;
select x.k, y.v, z.v from t1 x left join v2 y on x.k = y.k left join v2 z on z.k = y.k where z.v < 3 order by 1, 2;
select x.k, y.k, y.v from t1 x left join vj y on x.k = y.k where y.v < 3 order by 1, 2;
select x.k, y.k, y.v from t1 x left join (select * from v2) y on x.k = y.k where y.v < 3 order by 1, 2;
-- a FULL join that becomes an ANTI join
create table t3(k int, v int, w int); insert into t3 values (null,4,2),(1,1,1),(2,null,3),(3,2,2);
create table t4(k int, v int, w int); insert into t4 values (1,1,2),(null,3,1),(2,2,2),(5,1,3);
select x2.k, x3.k, x3.v from (select v as k, k as v, w from t4 where k is null) x2 full join t3 x3 on x2.k = x3.k where x2.w <> x2.v and x3.k is null order by 1, 2, 3;
select x2.k, x3.k, x3.v from (select v as k, k as v, w from t4 limit 10) x2 full join t3 x3 on x2.k = x3.k where x2.w <> x2.v and x3.k is null order by 1, 2, 3;
select x2.k, x3.k, x3.v from (select k, v, w from t4 offset 0) x2 full join t3 x3 on x2.k = x3.k where x2.w <> x2.v and x3.k is null order by 1, 2, 3;
create view v3 as select * from t4 where w > 0;
select x2.k, x3.k, x3.v from v3 x2 full join t3 x3 on x2.k = x3.k where x2.w <> x2.v and x3.k is null order by 1, 2, 3;
select x2.k, x3.k, x3.v from v3 x2 full join t3 x3 on x2.k = x3.k where x2.w > 1 and x3.k is null order by 1, 2, 3;
select x1.k, x1.v, x4.w from (select x3.k, x3.v from v3 x2 full join t3 x3 on x2.k = x3.k where x2.w <> x2.v) x1 left join t4 x4 on x1.k = x4.k where x1.k is null order by 1, 2, 3;
explain (costs off) select x.k, y.k, y.v from t1 x left join v2 y on x.k = y.k where y.v > 1;
-- an equality of two columns of the side that is kept says nothing about its rows
create table t5(k int, v int, w int); insert into t5 values (1,1,3),(3,3,3),(3,4,1),(null,5,3);
select x2.*, x1.k, x3.k from (select k, v, w from t5 i) x1 right join (select k, v, w from t5 i) x2 on x1.k = x2.k and x2.k = x2.w left join (select k, v from t5) x3 on x1.k = x3.k where x2.w = 3 order by 1, 2, 4, 5;
select x2.*, x1.k from (select k, v, w from t5 i where v is not null) x1 right join (select k, v, w from t5 i) x2 on x1.k = x2.k and x2.k = x2.w where x2.w = 3 order by 1, 2, 4;
select x2.*, x1.k from (select k, v, w from t5 i) x2 left join (select k, v, w from t5 i) x1 on x1.k = x2.k and x2.k = x2.w where x2.w = 3 order by 1, 2, 4;
select x2.*, x1.k from (select k, v, w from t5 i) x2 left join (select k, v, w from t5 i) x1 on x1.k = x2.k and x1.w = x2.k where x2.w = 3 order by 1, 2, 4;
select x2.*, x1.k from (select k, v, w from t5 i) x2 left join (select k, v, w from t5 i) x1 on x1.k = x2.k and x2.k = 3 order by 1, 2, 4;
