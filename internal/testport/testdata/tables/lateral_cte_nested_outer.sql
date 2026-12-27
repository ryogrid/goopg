-- a CTE in the body of a LATERAL subquery reads the outer query in a subquery of its own
create schema rn; set search_path=rn; create table d (id int, a int, m int); create table c (id int, k int); insert into d values (1,1,1),(2,1,5),(3,4,1); insert into c values (1,1),(2,4);
select t1.m from d t1 join lateral (with t3 as (select t4.y b from (select 1 y from d t5 where t5.id = t1.a) t4) select t7.b k from t3 t7 group by t7.b) t2 on t1.m = t2.k order by 1;
select t1.m, y from d t1 join lateral (with t3 as (select v from (select t5.k v from c t5 where t5.id = t1.id) q) select t9.v y, t1.a b from t3 t9) t2 on t1.m = t2.y order by 1;
select t1.m from d t1 where t1.m in (with t3 as materialized (select v from (select t5.k v from c t5 where t5.id = t1.id offset 0) q) select v from t3) order by 1;
select t1.m from d t1 where exists (with t3 as materialized (select v from (select t5.k v from c t5 where t5.id = t1.id offset 0) q) select v from t3 where v = 1) order by 1;
select t1.m, (with t3 as (select v from (select v + 1 as v from (select t5.k v from c t5 where t5.id = t1.id offset 0) r offset 0) q) select v from t3 where v < 9) from d t1 order by 1, 2;
set client_min_messages=warning; drop schema rn cascade;
