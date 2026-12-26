-- Everything that belongs to a role, or names it, follows the role and not its
-- name.
create role ren_a createdb; create role ren_m; create role ren_o;
grant ren_m to ren_a;
create schema ren; create schema ren_s authorization ren_a;
grant usage, create on schema ren to ren_a, ren_m, ren_o;
create table ren.base (a int, b int); insert into ren.base values (1, 2);
create table ren.secret (a int); insert into ren.secret values (7);
grant select, insert on ren.base to ren_a; grant update (b) on ren.base to ren_a;
set role ren_a;
create table ren.t (a serial primary key, b int); insert into ren.t (b) values (5);
create view ren.v as select * from ren.base;
create materialized view ren.mv as select * from ren.base;
create sequence ren.q;
create type ren.en as enum ('x', 'y');
create domain ren.dom as int check (value > 0);
create function ren.f() returns text language sql security definer as 'select current_user::text';
grant select on ren.v to ren_o; grant execute on function ren.f() to ren_o;
grant select on ren.t to ren_o with grant option;
alter default privileges in schema ren grant select on tables to ren_o;
reset role;
grant select on ren.t to ren_m;
alter table ren.base enable row level security;
create policy ren_p on ren.base to ren_a using (a = 1);
alter role ren_a set enable_sort = off; alter role ren_a in database postgres set enable_seqscan = off;
create foreign data wrapper ren_w; create server ren_srv foreign data wrapper ren_w;
alter server ren_srv owner to ren_a;
create user mapping for ren_a server ren_srv options (x 'y');
create publication ren_pub; alter publication ren_pub owner to ren_a;
prepare sel as select * from ren.t; prepare selv as select * from ren.v;
execute sel; execute selv;

create view ren_owners as
  select 'rel ' || relname as obj, relowner::regrole::text as owner, relacl::text as acl from pg_class
    where relnamespace = 'ren'::regnamespace and relkind <> 'i' and relkind <> 'c'
  union all select 'schema ' || nspname, nspowner::regrole::text, nspacl::text from pg_namespace where nspname like 'ren%'
  union all select 'type ' || typname, typowner::regrole::text, typacl::text from pg_type where typname in ('en', 'dom', 't', 'v')
  union all select 'func ' || proname, proowner::regrole::text, proacl::text from pg_proc where proname = 'f' and pronamespace = 'ren'::regnamespace
  union all select 'server ' || srvname, srvowner::regrole::text, srvacl::text from pg_foreign_server where srvname = 'ren_srv'
  union all select 'mapping', umuser::regrole::text, umoptions::text from pg_user_mapping where umserver = (select oid from pg_foreign_server where srvname = 'ren_srv')
  union all select 'pub ' || pubname, pubowner::regrole::text, null from pg_publication where pubname = 'ren_pub'
  union all select 'policy ' || polname, polroles::regrole[]::text, null from pg_policy where polname = 'ren_p'
  union all select 'setting', setrole::regrole::text, setconfig::text from pg_db_role_setting where setrole::regrole::text like 'ren%'
  union all select 'default', defaclrole::regrole::text, defaclacl::text from pg_default_acl where defaclnamespace = 'ren'::regnamespace
  union all select 'member of ' || roleid::regrole, member::regrole::text, grantor::regrole::text from pg_auth_members where roleid::regrole::text like 'ren%'
  union all select 'attacl ' || attname, null, attacl::text from pg_attribute where attrelid = 'ren.base'::regclass and attacl is not null;
select * from ren_owners order by obj collate "C", owner collate "C", acl collate "C";

-- a rename that is rolled back
begin;
alter role ren_a rename to ren_x;
select * from ren_owners order by obj collate "C", owner collate "C", acl collate "C";
set local role ren_x;
select * from ren.t; select ren.f(); insert into ren.t (b) values (6);
rollback;
select count(*) from ren_owners where owner = 'ren_x';
set role ren_a; select * from ren.t; reset role;
begin; savepoint s; alter role ren_a rename to ren_x; rollback to s;
select ren.f(); commit;

alter role ren_a rename to ren_b;
select * from ren_owners order by obj collate "C", owner collate "C", acl collate "C";
execute sel; execute selv;
set role ren_a;
-- another role takes the old name and has nothing of the old one
create role ren_a;
grant usage on schema ren to ren_a;
set role ren_a;
select * from ren.t; select * from ren.v; select * from ren.base; select ren.f(); select nextval('ren.q');
update ren.base set b = 1; alter table ren.t add c int; drop view ren.v; refresh materialized view ren.mv;
create table ren.no (a int);
reset role; set role ren_b;
select * from ren.t; select * from ren.v; select * from ren.base; select ren.f(); select nextval('ren.q');
update ren.base set b = 3; alter table ren.t add c int; refresh materialized view ren.mv; select * from ren.mv;
create table ren_s.made (a int); select * from ren.secret;
reset role; set role ren_o;
select * from ren.v; select ren.f(); select b from ren.t; select * from ren.base;
reset role;
\d ren.t
\dp ren.t
\restart
select * from ren_owners order by obj collate "C", owner collate "C", acl collate "C";
set role ren_b;
select * from ren.t; select * from ren.v; select ren.f(); update ren.base set b = 4; insert into ren.t (b) values (8);
reset role; set role ren_a;
select * from ren.t; select * from ren.v; select nextval('ren.q');
reset role; set role ren_o; select * from ren.v; select ren.f(); reset role;

-- names swapped
alter role ren_b rename to ren_t; alter role ren_a rename to ren_b; alter role ren_t rename to ren_a;
set role ren_a; select b from ren.t; reset role; set role ren_b; select b from ren.t; reset role;

-- a role that is dropped, and a new one of its name
create role ren_g; grant select on ren.secret to ren_g; set role ren_g; select * from ren.secret; reset role;
revoke select on ren.secret from ren_g; drop role ren_g; create role ren_g;
grant usage on schema ren to ren_g;
set role ren_g; select * from ren.secret; select * from ren.t; reset role;
select relacl from pg_class where oid = 'ren.secret'::regclass;
\restart
select * from ren_owners order by obj collate "C", owner collate "C", acl collate "C";
alter table ren.t owner to ren_b; alter view ren.v owner to ren_b; alter sequence ren.q owner to ren_b; alter materialized view ren.mv owner to ren_b;
select * from ren_owners where obj like 'rel%' order by obj collate "C";
set role ren_o; select * from ren.v; reset role;
set client_min_messages = warning;
drop view ren_owners; drop publication ren_pub; drop foreign data wrapper ren_w cascade;
drop type ren.en; drop domain ren.dom; drop sequence ren.q; drop table ren.t;
drop schema ren cascade; drop schema ren_s cascade;
alter default privileges for role ren_a in schema public revoke select on tables from ren_o;
drop role ren_a, ren_b, ren_g, ren_m, ren_o;
select rolname from pg_roles where rolname like 'ren%';
