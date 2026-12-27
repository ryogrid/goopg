-- P18-116: the whole row of a foreign table with a virtual generated column, whose server does not have it
create extension postgres_fdw;
do $$ begin execute format('create server s foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for public server s options (user 'postgres');
create table ra (id int, k int);
insert into ra values (1, 1), (2, 1), (3, 2), (4, 9);
analyze ra;
create foreign table a (id int, k int) server s options (table_name 'ra', use_remote_estimate 'true');
create foreign table v (id int, k int, g int generated always as (k * 2) virtual) server s options (table_name 'ra', use_remote_estimate 'true');
select array_agg(t1 order by t1.id) from v t1 join a t3 on t1.id = t3.id;
select t1, t3.id from v t1 right join a t3 on t1.k = t3.id order by t3.id, t1.id;
select t1, t3, t1 is null from v t1 full join v t3 on t1.k = t3.id order by t3.id, t1.id;
select t1.id, count(t1) from a t3 left join v t1 on t1.k = t3.id group by t1.id order by t1.id;
select t1.g, t1 from v t1 join a t3 on t1.id = t3.id order by t1.id;
select t1 from v t1 where t1.g > 2 and t1::text like '%4%' order by t1.id;
