-- Whole rows of foreign partitions, and the columns of relations with one name.
create table rco_a (id int primary key, v int, w text); insert into rco_a select i, i % 10, i from generate_series(1, 1000) i;
create table rco_b (id int primary key, v int, w text); insert into rco_b select i, i % 10, i from generate_series(1, 1000) i; vacuum analyze rco_a, rco_b;
create extension postgres_fdw;
do $$ begin execute format('create server rco_lb foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for current_user server rco_lb options (user 'postgres', password_required 'false');
create foreign table rco_fa (id int, v int, w text) server rco_lb options (table_name 'rco_a'); create foreign table rco_fb (id int, v int, w text) server rco_lb options (table_name 'rco_b');
create table rco_p (id int, v int, w text) partition by range (id);
create foreign table rco_p1 partition of rco_p for values from (0) to (500) server rco_lb options (table_name 'rco_a');
create foreign table rco_p2 partition of rco_p for values from (500) to (1500) server rco_lb options (table_name 'rco_b');
explain (costs off) select t1.wr, t2.wr from (select t1 wr, id from rco_p t1 where id % 25 = 0) t1 full join (select t2 wr, id from rco_p t2 where id % 25 = 0) t2 on t1.id = t2.id order by 1, 2;
explain (costs off, verbose) select t1.wr, t2.wr from (select t1 wr, id from rco_p t1 where id % 25 = 0) t1 full join (select t2 wr, id from rco_p t2 where id % 25 = 0) t2 on t1.id = t2.id order by 1, 2;
explain (costs off) select t1 from rco_p t1 order by 1;
explain (costs off, verbose) select t1, t1.id from rco_p t1 order by 1;
explain (costs off, verbose) select p from rco_p p;
explain (verbose, costs off) select fb.*, fa.* from rco_fb fb inner join (select * from rco_fa fa where exists (select 1 from rco_fb fb where fb.v = fa.v)) fa on fb.v = fa.id inner join (select * from rco_fb fb where exists (select 1 from rco_fa fa where fb.v = fa.v)) f2 on fb.v = f2.v where fb.id > 900 order by fb.id limit 10;
