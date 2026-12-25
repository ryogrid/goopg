-- The members of a partitioned table count their columns from 0, whatever the place of
-- the table in the FROM clause is, and the foreign join below has no plan for b alone.
create extension postgres_fdw;
do $$begin execute format('create server s foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end$$;
create user mapping for current_user server s options (user 'postgres');
create table r (id int, k int, s text);
create table d (k int, n int, s text) partition by list (k);
create table d1 partition of d for values in (0, 1);
create table d2 partition of d default;
create index on d (k);
insert into r select i, i % 4, 't' || i % 3 from generate_series(1, 12) i;
insert into d select i % 4, i, 't' || i % 5 from generate_series(1, 12) i;
create foreign table b (id int, k int, s text) server s options (table_name 'r');
select t1.id, t1.s, t2.n, t3.k from b t1 join d t2 on t1.id = t2.k join b t3 on t1.id = t3.id order by 1, 2, 3, 4;
select count(*) from d t0 where t0.s in (select t1.s from b t1 join d t2 on t1.id = t2.k join d t4 on t1.s = t4.s join b t3 on t1.id = t3.id);
set enable_hashjoin = off;
set enable_mergejoin = off;
select t1.id, t1.s, t2.n, t3.k from b t1 join b t3 on t1.id = t3.id and t1.k < t3.k + 1 join d t2 on t1.id = t2.k order by 1, 2, 3, 4;
