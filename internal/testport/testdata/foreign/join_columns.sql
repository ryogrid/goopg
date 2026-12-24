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
