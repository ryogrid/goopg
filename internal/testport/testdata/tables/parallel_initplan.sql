-- An InitPlan with a Gather of its own is evaluated while the Gather above has
-- registered its shared hash tables; so are two Gathers below one join.
create table pi (id int, k int);
insert into pi select g, g % 50 from generate_series(1, 3000) g;
create table pp (id int, k int) partition by range (id);
create table pp1 partition of pp for values from (0) to (1500);
create table pp2 partition of pp for values from (1500) to (4000);
insert into pp select g, g % 50 from generate_series(1, 3000) g;
analyze pi, pp;
set max_parallel_workers_per_gather = 2;
set parallel_setup_cost = 0; set parallel_tuple_cost = 0; set min_parallel_table_scan_size = 0;
set enable_mergejoin = off; set enable_nestloop = off;
select t1.id, t2.k from pi t1 join pi t2 on t1.id = t2.id where (select count(*) from pi t3 right join pi t4 on t3.id = t4.id) = t1.id;
select t1.id, t2.k from pp t1 join pp t2 on t1.id = t2.id where (select count(*) from pp t3 right join pp t4 on t3.id = t4.id) = t1.id;
select t1.k, count(*) from pp t1 join pi t2 on t1.id = t2.id where (select count(*) from pp t3 join pi t4 on t3.id = t4.id where t3.k = 7) = t1.k + 10 group by t1.k order by 1;
select t1.id from pi t1 join pi t2 on t1.id = t2.id where t1.id > (select max(t3.id) - 3 from pi t3 join pp t4 on t3.id = t4.id) order by 1;
select count(*) from pi t1 join pi t2 on t1.id = t2.id where t1.k < (select count(*) / 100 from pi t3 left join pp t4 on t3.id = t4.id where t3.id > (select avg(t5.id) from pi t5 join pi t6 on t5.id = t6.id));
select t1.id, (select count(*) from pi t3 join pi t4 on t3.id = t4.id) from pi t1 join pi t2 on t1.id = t2.id where t1.id < 4 order by 1;
select a.k, a.n, b.n from (select t1.k, count(*) n from pi t1 join pi t2 on t1.id = t2.id group by t1.k offset 0) a join (select t1.k, sum(t1.id) n from pp t1 join pp t2 on t1.id = t2.id group by t1.k offset 0) b on a.k = b.k where a.k < 4 order by 1;
select count(*) from (select t1.id from pi t1 join pi t2 on t1.id = t2.id offset 0) a join (select t1.id from pp t1 join pp t2 on t1.id = t2.id offset 0) b on a.id = b.id;
set enable_parallel_hash = off;
select t1.id, t2.k from pi t1 join pi t2 on t1.id = t2.id where (select count(*) from pi t3 right join pi t4 on t3.id = t4.id) = t1.id;
select count(*) from (select t1.id from pi t1 join pi t2 on t1.id = t2.id offset 0) a join (select t1.id from pp t1 join pp t2 on t1.id = t2.id offset 0) b on a.id = b.id;
drop table pi, pp;
