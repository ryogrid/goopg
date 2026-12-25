-- the order of the query has a column of a relation outside the partitionwise join
create schema pwo; set search_path = pwo;
create extension if not exists postgres_fdw;
do $$ begin
  execute format('create server pwos foreign data wrapper postgres_fdw options (host ''127.0.0.1'', port %L, dbname %L, use_remote_estimate ''true'')', current_setting('port'), current_database());
  execute format('create user mapping for current_user server pwos options (user %L)', current_user);
end $$;
create table a1r (id int, k int); insert into a1r values (1, 0), (2, 1), (3, 1);
create table a2r (id int, k int); insert into a2r values (4, 2), (7, 3), (10, 2), (5, null);
create table c (id int, k int); insert into c values (1, 1), (2, null), (3, 3), (11, 0);
create table a (id int, k int) partition by list (k);
create foreign table a1 partition of a for values in (0, 1) server pwos options (schema_name 'pwo', table_name 'a1r');
create foreign table a2 partition of a default server pwos options (schema_name 'pwo', table_name 'a2r');
analyze a1r, a2r, c;
set enable_partitionwise_join = on;
select x.k, t3.id, t4.id from a t3 full join a t4 on t3.k = t4.k, c x order by 1, 2, 3 limit 6;
select t3.id, x.k, t4.id from a t3 full join a t4 on t3.k = t4.k, c x order by 1, 2, 3 limit 6;
select t3.id, x.k, t4.id from a t3 join a t4 on t3.k = t4.k, c x order by x.k desc, 1, 3 limit 6;
select t3.id, x.k from a t3 join a t4 on t3.k = t4.k join c x on x.k = t4.k order by x.k, 1 limit 6;
select t3.id, t4.id from a t3 full join a t4 on t3.k = t4.k order by 1, 2 limit 4;
set client_min_messages = warning; drop schema pwo cascade; drop server pwos cascade;
