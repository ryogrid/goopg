-- P18-117: the first error of a server is reported, not what follows from it in the aborted transaction
create extension postgres_fdw;
do $$ begin execute format('create server s foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for public server s options (user 'postgres');
create table ra (id int, k int);
insert into ra values (1, 1), (2, 1), (3, 2), (4, 9);
analyze ra;
create foreign table a (id int, k int) server s options (table_name 'ra', use_remote_estimate 'true');
create foreign table v (id int, k int, nope int) server s options (table_name 'ra', use_remote_estimate 'true');
select v.id, v.nope from v join a on a.id = v.id;
select v.id, v.nope from v, a;
select v.id, v.nope from a join v on a.id = v.id;
select v.id, v.nope from v left join a on a.id = v.id;
select v.id, v.nope from v join ra on ra.id = v.id;
select v.id, v.nope from v join a on a.id = v.id for update of v;
select a.id from a where exists (select from v where v.nope = a.id);
update v set k = 1 from a where a.id = v.nope;
select a.id from a order by a.id limit 1;
