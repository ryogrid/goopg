-- The right side of a semijoin is made unique by one member of each equivalence class.
create table t1 (x int, w int);
create table t2 (y int, z int, v int);
insert into t1 select i, i % 5 from generate_series(1, 200) i;
insert into t2 select i % 50, i % 7, i from generate_series(1, 2000) i;
analyze t1;
analyze t2;
explain (costs off) select x from t1 where x in (select y from t2 where z = t1.x);
select x from t1 where x in (select y from t2 where z = t1.x) order by x;
explain (costs off) select t1.x from t1 join t1 b on b.x = t1.x where exists (select 1 from t2 where y = t1.x and z = b.x);
select count(*), sum(t1.x) from t1 join t1 b on b.x = t1.x where exists (select 1 from t2 where y = t1.x and z = b.x);
select count(*), sum(t1.x) from t1 join t1 b on b.w = t1.w where exists (select 1 from t2 where y = t1.x and z = b.w and v = t1.w);
explain (costs off) select t1.x from t1 where (x, w) in (select y, y from t2);
select x, w from t1 where (x, w) in (select y, y from t2) order by x;
select count(*) from t1 where (x, w) in (select t2.y, u.z from t2 join t2 u on t2.y = u.z and t2.v = u.v);
