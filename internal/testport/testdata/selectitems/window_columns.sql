-- See TestPort_SelectItems. Columns below windows, by relation and beside a semi join.
create temp table a (id int, k int, v int, s text); insert into a values (1,0,1,'a'),(2,1,null,'b'),(3,1,2,null),(4,2,2,'c'),(5,null,3,'a');
create temp table c (id int, k int, v int); insert into c values (1,1,1),(2,null,2),(3,3,null),(4,3,1),(5,1,5),(11,0,0);
select rank() over (partition by t1.id order by t1.id) as k, t1.id from a t1 join a t2 on t1.id = t2.id where t1.id in (select t4.id as k from c t4) order by 2;
select count(*) over (order by t1.id) as k, t1.id from a t1 right join a t2 on t1.id = t2.id where t1.id in (select t3.k from (select t4.id as k from c t4) t3 join a t5 on t3.k = t5.id) order by 2;
select rank() over (order by t1.id) as k, t1.id, t2.s from a t1, a t2 where t1.id = t2.id and t1.id in (select t4.id as k from c t4, a t5 where t4.id = t5.id) order by 2;
select max(t2.v) over (order by t1.id) as k, count(*) over (partition by t2.k), t1.* from a t1, a t2 where t1.id = t2.id and t1.id in (select t4.id as k from c t4, a t5 where t4.id = t5.id) order by t1.id;
select t1.id, rank() over (partition by t1.k), rank() over (partition by t1.k order by t1.id) from a t1 order by 1;
select t1.id, rank() over (order by t1.id), sum(t1.v) over (order by t1.k), sum(t1.v + t2.v) over (partition by t2.k) from a t1, a t2 where t1.id = t2.id order by 1;
select t1.k, rank() over (order by t1.k), rank() over (order by sum(t1.v)), sum(count(*)) over (order by t1.k desc) from a t1 group by t1.k order by 1;
select t1.id, t2.* from a t1, lateral (select rank() over (order by t3.id), sum(t3.v + t1.v) over (partition by t3.k order by t3.id) from c t3 where t3.id <= t1.id) t2 order by 1, 2, 3;
select a.id, sum(a.v) over w1, count(a.s) over w2 from a window w1 as (order by a.id), w2 as (partition by a.k order by a.id) order by 1;
select a.id, sum(a.v) over (order by a.id), count(b.s) over (order by b.id) from a order by 1;
