-- The columns of a subquery that the query around it reads.
create extension postgres_fdw;
do $$ begin execute format('create server fsq_lb foreign data wrapper postgres_fdw options (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); end $$;
create user mapping for current_user server fsq_lb options (user 'postgres', password_required 'false');
create table fsq_r (id int, k int, v int);
insert into fsq_r values (1, 4, 1), (2, null, 5), (3, 1, null), (4, 2, 2);
create foreign table fsq (id int, k int, v int) server fsq_lb options (table_name 'fsq_r');
-- A subquery in a subquery numbers its tables anew, and its columns can have the same names.
select t1.k from (select t2.k as k from (select distinct t3.id as k from fsq t3) t2) t1 order by 1;
select t1.k from (select * from (select t2.id as k from fsq t2 order by 1) t3) t1;
select t1.k from (select * from (select distinct on (1) t2.id as k, t2.v from fsq t2 order by 1, 2) t3) t1;
select t1.k from (select t2.k from fsq t0, (select t3.id as k from fsq t3 order by 1 limit 3) t2 where t0.id = t2.k) t1 order by 1;
explain (verbose, costs off) select t1.k from (select t2.k as k from (select distinct t3.id as k, t3.v from fsq t3) t2) t1;
-- The body of a sublink that is planned as one relation gives all its columns to the join.
select t1.id from fsq t1 where t1.id in (select t2.k from fsq t2 join lateral (select t4.id as k from fsq t4 where t2.id = t4.id offset 0) t3 on t2.id = t3.k) order by 1;
select t1.id from fsq t1 where t1.id in (select t2.k from fsq t2 join (select t4.id as k from fsq t4 offset 0) t3 on t2.id = t3.k) order by 1;
select t1.id from fsq t1 where exists (select from fsq t2 join lateral (select t4.id as k from fsq t4 where t2.id = t4.id offset 0) t3 on t2.id = t3.k where t1.id = t2.k) order by 1;
select t1.id from fsq t1 where not exists (select from fsq t2 left join (select t4.id as k from fsq t4 offset 0) t3 on t2.v = t3.k where t1.id = t2.k) order by 1;
