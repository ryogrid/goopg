-- The join of l3 and o3 is made here, in the order of lk, which the joins that a server
-- makes do not return.
create extension postgres_fdw; create schema w; set search_path = w, public;
do $$ begin execute format('create server mak1 foreign data wrapper postgres_fdw options (dbname %L, host %L, port %L, use_remote_estimate ''true'')', current_database(), '127.0.0.1', current_setting('port'));
 execute format('create server mak2 foreign data wrapper postgres_fdw options (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); end $$;
create user mapping for current_user server mak1 options (user 'postgres', password_required 'false'); create user mapping for current_user server mak2 options (user 'postgres', password_required 'false');
create table ro1 (ok int); create table ro2 (ok int); create table ro3 (ok int); create table rl1 (lk int, q int, m text); create table rl2 (lk int, q int, m text); create table rl3 (lk int, q int, m text);
insert into ro1 select g * 3 from generate_series(0, 4) g; insert into ro2 select g * 3 + 1 from generate_series(0, 4) g; insert into ro3 select g * 3 + 2 from generate_series(0, 4) g;
insert into rl1 select g % 5 * 3, nullif(g % 7, 1), g % 3 from generate_series(1, 15) g; insert into rl2 select g % 5 * 3 + 1, nullif(g % 7, 1), g % 3 from generate_series(1, 15) g; insert into rl3 select g % 5 * 3 + 2, nullif(g % 7, 1), g % 3 from generate_series(1, 15) g;
set enable_partitionwise_join = on;
create table o (ok int) partition by list (ok); create table l (lk int, q int, m text) partition by list (lk);
create foreign table o1 partition of o for values in (0, 3, 6, 9, 12) server mak1 options (table_name 'ro1'); create foreign table o2 partition of o for values in (1, 4, 7, 10, 13) server mak1 options (table_name 'ro2'); create foreign table o3 partition of o for values in (2, 5, 8, 11, 14) server mak1 options (table_name 'ro3');
create foreign table l1 partition of l for values in (0, 3, 6, 9, 12) server mak1 options (table_name 'rl1'); create foreign table l2 partition of l for values in (1, 4, 7, 10, 13) server mak1 options (table_name 'rl2'); create foreign table l3 partition of l for values in (2, 5, 8, 11, 14) server mak2 options (table_name 'rl3');
analyze o; analyze l;
select distinct ok from o, l where ok = lk and q is null order by 1 desc nulls last;
select distinct ok from o, l where ok = lk and q is null and m = '1' order by 1 desc nulls last;
select distinct ok from o, l where ok = lk and q < 3 and m = '1' order by 1;
select ok, count(*) from o, l where ok = lk and q is null group by ok order by 1 desc limit 3;
