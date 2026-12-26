-- ALTER ROLE / DATABASE ... SET: which names, values and rights are checked. The texts for values
-- out of range differ, so only the SQLSTATEs are compared there.
create role su1 superuser; create role joe login createrole; create role kid login; grant kid to joe with admin option; create database d1 owner joe;
load 'plpgsql';
alter role joe set plpgsql.bogus='x';
alter user joe set plpgsql.bogus='x';
alter role all set plpgsql.bogus='x';
alter role joe in database d1 set plpgsql.bogus='x';
alter role all in database d1 set plpgsql.bogus='x';
alter database d1 set plpgsql.bogus='x';
alter role joe reset plpgsql.bogus;
alter role all reset plpgsql.bogus;
alter role joe in database d1 reset plpgsql.bogus;
alter database d1 reset plpgsql.bogus;
alter role joe set nosuch='x'; alter role joe reset nosuch; alter role all set nosuch=1; alter role joe in database d1 set nosuch=1; alter database d1 set nosuch=1; alter database d1 reset nosuch; alter user joe reset nosuch;
alter role joe set "1a.x"='x'; alter role joe reset "1a.x"; alter database d1 set "1a.x"='x'; alter role joe set "a..b"=1; alter role joe set a.b = 1; alter role joe set A.C = 1, 2;
\set VERBOSITY sqlstate
alter role joe set work_mem = '1kB'; alter role joe set work_mem='zz'; alter role joe set work_mem='64'; alter role joe set WORK_MEM=128;
alter role joe set enable_seqscan = 'maybe'; alter role joe set enable_seqscan=on; alter role joe set datestyle='xx'; alter role joe set datestyle=iso,mdy;
alter role all set work_mem='1kB'; alter database d1 set work_mem='1kB'; alter role joe in database d1 set work_mem='1kB';
alter role joe set client_min_messages='bad'; alter role joe set timezone='Nowhere/x'; alter role joe set search_path=a,"B c"; alter role joe set client_encoding='bad';
alter role joe set shared_buffers='1GB'; alter role joe set port=1; alter role joe set server_version='1'; alter role joe reset shared_buffers; alter role joe set log_connections=on; alter role joe set autovacuum=on;
\set VERBOSITY default
set client_min_messages = warning;
alter role joe set sort_mem=100; alter role joe set role='joe'; alter role joe set session_authorization='joe';
\set VERBOSITY sqlstate
alter role joe set random_page_cost=-1; alter role joe set random_page_cost='1x'; alter role joe set statement_timeout='-5'; alter role joe set statement_timeout='5parsec';
\set VERBOSITY default
alter role nosuch set work_mem='1MB'; alter role nosuch set nosuch=1; alter database nosuch set nosuch=1; alter role joe in database nosuch set work_mem=100; alter role joe in database nosuch set nosuch=100;
alter role joe set work_mem from current; alter role joe set work_mem to default; alter role joe set time zone 'UTC'; alter role joe set time zone local;
alter role joe set names 'utf8'; alter database d1 set work_mem from current; alter database d1 set work_mem to default;
select setrole::regrole, setdatabase>0 d, unnest(setconfig) c from pg_db_role_setting order by 1,2,3;
\c - joe
alter role joe set a.z=1; alter role joe reset a.b; alter role joe set log_statement='all'; alter role joe reset log_statement; alter role joe reset work_mem; alter role kid set work_mem=100; alter role kid set a.b=1; alter role postgres set work_mem=100; alter role all set work_mem=100; alter role all in database d1 set work_mem=100;
alter role joe in database d1 set work_mem=100; alter role joe in database postgres set work_mem=100; alter database postgres set work_mem=100; alter database d1 set a.b=1; alter database d1 set log_statement='all'; alter database d1 set work_mem=200;
create function pg_temp.f() returns int language sql set a.b=1 as 'select 1'; create function pg_temp.f() returns int language sql set log_statement='all' as 'select 1';
create function pg_temp.f() returns int language sql set sort_mem='200' as 'select 1'; alter function pg_temp.f() set a.b=1;
alter role joe reset all; alter database d1 reset all; alter role postgres reset all; alter role all reset all; alter database postgres reset all;
\c - postgres
select setrole::regrole, setdatabase>0 d, unnest(setconfig) c from pg_db_role_setting order by 1,2,3;
grant set on parameter log_statement, a.b to joe;
\c - joe
alter role joe set log_statement='all'; alter role joe set a.b=1; alter role joe set a.c=1; alter role joe reset all;
\c - postgres
select setrole::regrole, setdatabase>0 d, unnest(setconfig) c from pg_db_role_setting order by 1,2,3;
begin; alter role joe set work_mem='3MB'; rollback;
select setrole::regrole, setdatabase>0 d, unnest(setconfig) c from pg_db_role_setting order by 1,2,3;
