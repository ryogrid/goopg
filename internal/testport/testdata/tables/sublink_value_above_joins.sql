-- The value that the body of an IN gives has no name in the statement. A join above
-- the one with the sublink may compare it, as t4.s here.
create table a (id int, k int, v int, s text);
create table d (k int, n numeric, s text);
insert into a select i, i%4, i, substr('abcdeab', i % 8, 1 + i % 2) from generate_series(1, 12) i;
insert into d select i%4, i, substr('abcdeab', i % 8, 1 + i % 2) from generate_series(1, 12) i;
analyze a;
analyze d;
select count(*) from a t2 full join a t3 on t2.id = t3.id right join d t4 on t2.s = t4.s join a t5 on t2.id = t5.id where t2.id = t2.id and t2.s in (select min(t6.s) from a t6);
select t5.id, t4.n from a t2 full join a t3 on t2.id = t3.id right join d t4 on t2.k = t4.k join a t5 on t2.id = t5.id where t2.id = t2.id and t2.k in (select 1 from a t6 cross join d t7) order by 1, 2;
-- One condition of each equivalence class is checked at a join, beside outer joins too.
set enable_hashjoin = off;
set enable_mergejoin = off;
explain (costs off) select count(*) from (a t1 join a t2 on t1.id = t2.id) left join d on d.k = t1.k join a t3 on t3.id = t1.id and t3.id = t2.id;
select count(*) from (a t1 join a t2 on t1.id = t2.id) left join d on d.k = t1.k join a t3 on t3.id = t1.id and t3.id = t2.id;

-- The value of the IN reaches a join above through a condition on the same column.
select t1.id as k, t1.id as k1, t1.id as k2 from a t1 right join a t2 on t1.id = t2.id and t1.id = t1.id cross join a t3 join a t4 on t3.id = t4.id where nullif(t2.v, -1) is not null and t2.v in (select -1 from a t5 join a t6 using (id) where t5.id = t5.id);
select t1.id, t3.id from a t1 right join a t2 on t1.id = t2.id and t1.id = t1.id cross join a t3 join a t4 on t3.id = t4.id where nullif(t2.v, -1) is not null and t2.v in (select 2 from a t5 join a t6 using (id) where t5.id = t5.id) order by 1, 2;
