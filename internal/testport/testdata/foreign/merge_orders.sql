-- The remote order of a foreign join that a merge join above it reads: by the first
-- member of the class of its key, and for FULL JOINs too.
create table a (id int primary key, v int, w text);
insert into a select i, i % 10, i from generate_series(1, 1000) i;
create table b (id int primary key, v int, w text);
insert into b select i, i % 10, i from generate_series(1, 990) i;
vacuum analyze a, b;
create extension postgres_fdw;
do $$ begin execute format('create server lo foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L, use_remote_estimate %L)', '127.0.0.1', current_setting('port'), current_database(), 'true'); end $$;
create user mapping for current_user server lo options (user 'postgres', password_required 'false');
create foreign table fa (id int, v int, w text) server lo options (table_name 'a');
create foreign table fb (id int, v int, w text) server lo options (table_name 'b');
set enable_hashjoin = off;
set enable_nestloop = off;
set enable_sort = off;
explain (verbose, costs off) select a.id, t2.id, t3.id from a left join (fa t2 join fb t3 on t2.id = t3.id) on t3.id = a.id;
select count(*), count(t2.id), sum(t3.id) from a left join (fa t2 join fb t3 on t2.id = t3.id) on t3.id = a.id;
explain (verbose, costs off) select a.id, t2.id, t3.id from a full join (fa t2 full join fb t3 on t2.id = t3.id) on t3.id = a.id;
select count(*), count(t2.id), count(t3.id), count(a.id) from a full join (fa t2 full join fb t3 on t2.id = t3.id) on t3.id = a.id;
explain (verbose, costs off) select a.id, t2.id, t3.id from a full join (fa t2 left join fb t3 on t2.id = t3.id) on t2.id = a.id;
select count(*), count(t2.id), count(t3.id), count(a.id) from a full join (fa t2 left join fb t3 on t2.id = t3.id) on t2.id = a.id;
explain (verbose, costs off) select a.id, t2.id, t3.id from a full join (fa t2 left join fb t3 on t2.id = t3.id) on t3.id = a.id;
select count(*), count(t2.id), count(t3.id), count(a.id) from a full join (fa t2 left join fb t3 on t2.id = t3.id) on t3.id = a.id;
-- not by a relation inside of an EXISTS
explain (verbose, costs off) select x.id, y.id from (select id from fa where exists (select from fb where fb.id = fa.id)) x right join (select id from fa where exists (select from fb where fb.id = fa.id)) y on x.id = y.id order by x.id limit 3;
select x.id, y.id from (select id from fa where exists (select from fb where fb.id = fa.id)) x right join (select id from fa where exists (select from fb where fb.id = fa.id)) y on x.id = y.id order by x.id limit 3;
