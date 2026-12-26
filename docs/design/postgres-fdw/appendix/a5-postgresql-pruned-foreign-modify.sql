-- PostgreSQL 18.3 changes the wrong table, or crashes, if the executor prunes a
-- partition before a foreign one of an UPDATE or DELETE. See the .md file.
-- Run in a scratch database of a throwaway cluster as the superuser postgres:
-- the last EXECUTE ends the server process.
create extension postgres_fdw;
do $$ begin
  execute format('create server loop foreign data wrapper postgres_fdw options (dbname %L, port %L, host ''127.0.0.1'')',
    current_database(), current_setting('port'));
end $$;
create user mapping for current_user server loop options (user 'postgres', password_required 'false');
set plan_cache_mode = force_generic_plan;

create table r1 (k int, v text);
create table r2 (k int, v text);
insert into r1 values (1, 'one');
insert into r2 values (2, 'two');
create table t (k int, v text) partition by list (k);
create foreign table t1 partition of t for values in (1) server loop options (table_name 'r1');
create foreign table t2 partition of t for values in (2) server loop options (table_name 'r2');

-- 1. The UPDATE for t2 goes to r1: its row has k = 1, and becomes 'two0'.
prepare u (int) as update t set v = v || pg_backend_pid() * 0 where k = $1;
explain (verbose, costs off) execute u (2);
execute u (2);
select 'r1', * from r1 union all select 'r2', * from r2;

-- 2. A local partition before the foreign one: the backend crashes.
create table r3 (k int, v text);
insert into r3 values (2, 'two');
create table s (k int, v text) partition by list (k);
create table s1 partition of s for values in (1);
create foreign table s2 partition of s for values in (2) server loop options (table_name 'r3');
prepare m (int) as update s set v = 'x' where k = $1;
execute m (2);
select * from r3;
