\set VERBOSITY verbose
reset foo.bar;
show foo.bar;
set foo2.bar to default;
show foo2.bar;
set nosuch=1;
set "1a.b"=1;
set a.b$=1;
set postgres_fdw.bogus='x';
set postgres_fdw.application_name='zz';
alter role postgres reset all;
load 'postgres_fdw';
show postgres_fdw.application_name;
show postgres_fdw.bogus;
set postgres_fdw.bogus='x';
select set_config('postgres_fdw.bogus','x',false);
alter role postgres set postgres_fdw.bogus='x';
alter role postgres set postgres_fdw.application_name='x';
alter role postgres reset all;
alter role postgres reset postgres_fdw.bogus;
alter system set postgres_fdw.bogus='x';
alter system set nosuch='x';
alter system reset nosuch;
alter system reset postgres_fdw.bogus;
alter system set "1a.x"='x';
grant set on parameter postgres_fdw.bogus to public;
grant set on parameter postgres_fdw.application_name to public;
create function ff() returns int language sql set postgres_fdw.bogus='x' as 'select 1';
create database d2; alter database d2 set postgres_fdw.bogus='x'; drop database d2;
select * from pg_get_loaded_modules();
select * from pg_settings where name like 'postgres_fdw%' \gx
reset postgres_fdw.application_name;
show postgres_fdw.application_name;
select current_setting('postgres_fdw.application_name') is null;
load 'nosuch'; load '/x/y'; load '$foo/x'; load ''; load '$libdir/postgres_fdw'; load 'postgres_fdw.so';
create role r1; set role r1; load 'postgres_fdw'; load '$libdir/plugins/a/b'; load '$libdir/plugins/a'; reset role; drop role r1;
select * from pg_get_loaded_modules();
load 'plpgsql'; set plpgsql.nosuch=1; select * from pg_get_loaded_modules();
load 'pgoutput';
create function f() returns int language c as 'postgres_fdw','nosuch';
create function postgres_fdw_handler() returns int language c as 'postgres_fdw'; 
\df+ postgres_fdw_handler
select prosrc, probin from pg_proc where proname='postgres_fdw_handler';
select postgres_fdw_handler() is null;
drop function postgres_fdw_handler();
create function postgres_fdw_handler() returns fdw_handler language c as 'postgres_fdw'; 
select postgres_fdw_handler();
select postgres_fdw_handler() is null;
drop function postgres_fdw_handler();
reset postgres_fdw.nosuch;
set postgres_fdw.nosuch to default;
\c
drop function if exists h2();
create function h2() returns fdw_handler language c as '$libdir/postgres_fdw','postgres_fdw_handler';
\sf h2
\c
set plpgsql.q = 1;
select * from pg_get_loaded_modules();
do $$ begin end $$;
select * from pg_get_loaded_modules();
set plpgsql.q = 2;
\c
create function pl() returns int language plpgsql as 'begin return 1; end';
select * from pg_get_loaded_modules();
\c
select pl();
select * from pg_get_loaded_modules();
