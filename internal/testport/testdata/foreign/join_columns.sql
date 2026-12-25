-- The columns that joins of foreign tables with local and partitioned tables read.
create extension postgres_fdw;
do $$ begin execute format('create server fjc_lb foreign data wrapper postgres_fdw options (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); end $$;
create user mapping for current_user server fjc_lb options (user 'postgres', password_required 'false');
create table fjc_r1 (id int, v int, w int, s text); create table fjc_r2 (id int, v int, w int, s text);
insert into fjc_r1 values (1, 1, 2, 'a'), (2, 3, 2, 'b'), (3, 3, null, null); insert into fjc_r2 values (5, 5, 5, 'a'), (6, null, 6, 'c'), (7, 7, 1, 'b');
create table fjc_p (id int, v int, w int, s text) partition by range (id);
create foreign table fjc_p1 partition of fjc_p for values from (0) to (4) server fjc_lb options (table_name 'fjc_r1');
create foreign table fjc_p2 partition of fjc_p for values from (4) to (9) server fjc_lb options (table_name 'fjc_r2');
create table fjc_l as select * from fjc_p;
-- A restriction makes v equal to id, and id is joined: every member of the class is fetched.
set enable_nestloop = off;
select t1.id from fjc_l t1 join fjc_p1 t3 on t1.id = t3.id where t3.id = t3.v order by 1;
select t1.id from fjc_l t1 join fjc_p t3 on t1.id = t3.id where t3.id = t3.v order by 1;
select t1.id from fjc_p t1 join fjc_p t3 on t1.id = t3.id where t3.id = t3.v order by 1;
select t1.id from fjc_p t1, lateral (select t3.id from fjc_p t3 where t3.id = t3.v and t1.id = t3.id) t2 order by 1;
select t1.id from fjc_l t1 join fjc_p1 t3 on t1.id = t3.id and t1.id = t3.v order by 1;
select t1.id, t3.w from fjc_l t1 left join fjc_p t3 on t1.id = t3.id and t3.id = t3.v order by 1;
select t1.id, t3.w from fjc_l t1 left join fjc_p1 t3 on t1.id = t3.id where t3.id = t3.v order by 1;
select t1.id from fjc_l t1 where exists (select 1 from fjc_p t3 where t1.id = t3.id and t3.id = t3.v) order by 1;
select t1.id from fjc_l t1 where not exists (select 1 from fjc_p t3 where t1.id = t3.id and t3.id = t3.v) order by 1;
select t1.id from fjc_l t1 where t1.w in (select t3.id from fjc_p t3 join fjc_l t4 on t3.id = t4.v where t3.id = t3.v) order by 1;
explain (verbose, costs off) select t1.s from fjc_l t1 join fjc_p1 t3 on t1.id = t3.id where t3.w = t3.v;
-- The conditions of a view inside of a subquery.
create view fjc_v as select a.id, b.w as bw, a.s from fjc_p a left join fjc_p b on a.w = b.w;
select k from (select t2.id as k from fjc_v t2) t1 order by 1;
select count(k), count(w) from (select k, w from (select t2.id as k, t2.bw as w from fjc_v t2) t1) t0;
select count(k) from (select t2.id as k from (select a.id from fjc_p1 a, fjc_p b where a.w = b.w and b.v is not null) t2) t1;
-- A subquery that is hashed reads the column of the condition only.
select t1.id from fjc_p1 t1 left join fjc_p t2 on exists (select 1 from fjc_p1 t4 join fjc_p1 t5 on t4.id = t5.id where t4.id = t1.id) and t2.id = 5 order by 1;
select t1.id, t2.id from fjc_p1 t1 left join fjc_p t2 on exists (select 1 from fjc_p1 t4 join fjc_p1 t5 on t4.id = t5.id where t4.id = t1.id) and t2.id = 5 order by 1;
explain (verbose, costs off) select 1 from fjc_p1 t1 left join fjc_l t2 on exists (select 1 from fjc_p1 t4 join fjc_p1 t5 on t4.id = t5.id where t4.id = t1.id);
-- The relations of a subquery are not the target of a change.
begin; delete from fjc_p1 t1 using (select t3.id as k, count(*) as m, max(t3.s) as u from fjc_p1 t3 cross join lateral (select t3.id as k, t5.id as k1 from fjc_p1 t5) t4 join fjc_l t6 on t3.id = t6.id group by 1) t2 where t1.w = t2.k and t1.id = 1 returning t1.id, t2.k, t2.m; rollback;
begin; update fjc_p1 t1 set s = u from (select t3.id as k, count(*) as m, max(t3.s) as u from fjc_p1 t3 cross join lateral (select t3.id as k, t5.id as k1 from fjc_p1 t5) t4 join fjc_l t6 on t3.id = t6.id group by 1) t2 where t1.w = t2.k and t1.id = 1 returning t1.id, t2.k, t2.m, t1.s; rollback;
begin; delete from fjc_p t1 using fjc_l t2 where t1.id = t1.v and t1.id = t2.id returning t1.id, t2.*; rollback;
begin; update fjc_p t1 set w = 9 from fjc_l t2 where t1.id = t1.v and t1.id = t2.id returning t1.*, t2.id; rollback;
begin; delete from fjc_p1 t1 using fjc_l t2 where t1.id = t1.v and t1.id = t2.id returning t1.id, t2.*; rollback;
-- A subquery in a condition that is sent as a parameter has scans to plan, too.
select t1.id from fjc_p1 t1 where (select count(*) from fjc_p1 t5, lateral (select count(*) as k from fjc_p1 t7 where t5.id is null) t6) = t1.id;
-- The target of a change below an Incremental Sort.
set enable_hashjoin = off;
begin; with d as (delete from fjc_p t1 using fjc_p t2 where not exists (select from fjc_p t3 where t1.id = t3.id and t3.s = t2.s) and t1.id = t2.id returning t1.id, t2.w) select * from d order by 1; rollback;
begin; with d as (update fjc_p t1 set w = 7 from fjc_p t2 where not exists (select from fjc_p t3 where t1.id = t3.id and t3.v = t2.w) and t1.id = t2.id returning t1.id, t2.w) select * from d order by 1; rollback;
