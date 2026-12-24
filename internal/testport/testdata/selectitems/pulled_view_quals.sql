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
explain (costs off) select x.k, y.k, y.v from t1 x left join v2 y on x.k = y.k where y.v > 1;
