-- CREATE / ALTER / DROP ROLE and DATABASE by a role with CREATEROLE, a plain role and a superuser.
create role zcr createrole login
create role zsup superuser
create role zplain
create role zmem in role zcr
set role zcr
create role zplain password 'x'
create role zsup password 'x'
create role zx in role zsup
create role zy in role zplain
create role zz3 role zplain admin zcr
create role zown createdb
create role zown createrole login password 'a superuser b' connection limit 5 valid until '2030-01-01' role zplain
create role zown2 password null inherit nologin in group zown
create role zq superuser superuser
create role zq foo
create role zq connection limit -5
create role zq unencrypted password 'x'
create role none
create role public
create role current_user
create role pg_x
create role zq sysid
alter role zown nologin noinherit
alter role zown createdb
alter role zown replication
alter role zown bypassrls
alter role zown superuser
alter role zown nosuperuser
alter role zplain login
alter role zplain password 'y'
alter role zsup nologin
alter role zplain
alter role zsup
alter role current_user password 'y'
alter role zcr nologin
alter role zown set work_mem='5MB'
alter role zown reset work_mem
alter role zplain set work_mem='5MB'
alter role zsup set work_mem='5MB'
alter role current_user set work_mem='5MB'
alter role all set work_mem='5MB'
alter role all in database postgres set work_mem='5MB'
alter role pg_monitor set work_mem='5MB'
alter role pg_monitor nologin
alter role zplain rename to zplain2
alter role zsup rename to zsup3
alter role zown rename to zownr
alter role zownr rename to zown
alter role zcr rename to zcr2
alter role zown rename to zplain
alter role zown rename to pg_zown
alter group zown add user zmem
alter group zown drop user zmem
alter group zplain add user zcr
alter group zplain drop user zcr
alter group zown rename to zown9
alter group zown9 rename to zown
alter user zown with createrole
alter user zown user zmem
drop role zplain
drop role zsup
drop role zcr
drop role zown2
drop role zown, zplain
drop role nosuch
drop role if exists nosuch, zplain
create database zd1
create database zd2 owner zplain
reset role
set createrole_self_grant='set,inherit'
set role zcr
create role zself
reset role
reset createrole_self_grant
alter role zcr createdb
set role zcr
create database zd1
create database zd2 owner zplain
create database zd2 owner zself
create database zd2 owner nosuch
create database zd3 template zd1
alter database zd1 owner to zplain
alter database zd1 owner to zself
alter database postgres set work_mem='4MB'
alter database zd1 set work_mem='4MB'
alter database postgres owner to zcr
alter database postgres connection limit 3
alter database postgres rename to zz
alter database zd1 rename to zd1b
alter database zd1b rename to zd1
alter database nosuch connection limit 3
alter database nosuch owner to zcr
set role zmem
alter database zd1 set work_mem='3MB'
drop database zd1
alter role zmem password 'q'
alter role zown password 'q'
create role q1
drop role zmem
drop role zown
alter role zmem rename to zmm
reset role
select datname, datdba::regrole from pg_database where datname like 'z%' order by 1
select r.rolname,m.rolname,g.rolname,admin_option,inherit_option,set_option from pg_auth_members a join pg_roles r on r.oid=roleid join pg_roles m on m.oid=member join pg_roles g on g.oid=grantor where r.rolname like 'z%' order by 1,2,3
select rolname,rolsuper,rolinherit,rolcreaterole,rolcreatedb,rolcanlogin,rolreplication,rolbypassrls,rolconnlimit from pg_roles where rolname like 'z%' order by 1
drop database if exists zd1
drop database if exists zd2
drop database if exists zd3
drop role if exists zself,zx,zy,zz3,zp,zcr,zown,zown2,zmem,zsup,zplain
select rolname from pg_roles where rolname like 'z%' order by 1
-- The same from functions.
do $$ begin execute 'create role zdo'; end $$
do $$ begin create role zdo2; end $$
do $$ begin execute 'alter role zdo set work_mem=''3MB'''; end $$
do $$ begin execute 'create database zdo'; end $$
do $$ begin execute 'bogus'; end $$
do $$ begin execute 'create role zdo3'; exception when others then raise notice '%', sqlerrm; end $$
create function fr() returns void language plpgsql security definer as $$ begin execute 'create role zdo4 superuser'; end $$
create role znob
set role znob
do $$ begin execute 'create role zdo5'; end $$
select fr()
reset role
do $$ begin execute 'create database zdo'; end $$
select rolname,rolsuper from pg_roles where rolname like 'zdo%' order by 1
do $$ begin execute 'drop role zdo'; end $$
drop role zdo2
drop role zdo3
drop role zdo4
drop function fr()
drop role znob
begin
create database zdox
rollback
create role zv valid until 'infinity'
alter role zv valid until 'bogus'
select rolvaliduntil from pg_roles where rolname = 'zv'
drop role zv
