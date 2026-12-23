-- COMMENT ON every kind of object, kept over a restart.
create function cev() returns event_trigger language plpgsql as 'begin end';
create event trigger cet on ddl_command_start execute function cev();
comment on event trigger cet is 'zz event trigger';
create database csrc;
\c csrc
create role cr1; create role cr2; create schema cs; create schema cs2;
create table ct(a int constraint ck check (a > 0), b text, primary key (a)); create index ci on ct(b); create view cv as select a from ct;
create materialized view cmv as select a, b from ct; create sequence csq; create type cty as (a int, b int); create type cen as enum ('a', 'b');
create domain cd as int constraint cdc check (value > 0);
create function cf(int) returns int language sql as 'select 1'; create function cf(text) returns int language sql as 'select 1'; create procedure cp() language sql as 'select 1';
create function ctf() returns trigger language plpgsql as 'begin return new; end';
create aggregate cs.cag(int) (sfunc = int4pl, stype = int);
create function cop(int, int) returns bool language sql as 'select $1 = $2';
create operator === (leftarg = int, rightarg = int, function = cop);
create operator family cof using btree;
create operator class coc for type int using btree family cof as operator 1 <, operator 2 <=, operator 3 =, operator 4 >=, operator 5 >, function 1 btint4cmp(int, int);
create collation ccl from "C"; create conversion ccv for 'LATIN1' to 'UTF8' from iso8859_1_to_utf8;
create text search configuration ctc (copy = pg_catalog.simple);
create statistics cs.cst on a, b from ct; create publication cpb for table ct; create rule cru as on insert to ct do also nothing;
create trigger ctr before insert on ct for each row execute function ctf();
create policy cpo on ct; create foreign data wrapper cfw; create server csv foreign data wrapper cfw; create foreign table cft(a int) server csv;
create access method cam type table handler heap_tableam_handler; create cast (cty as text) with inout;
create database cdb;
comment on access method cam is 'zz access method';
comment on aggregate cs.cag(int) is 'zz aggregate';
comment on cast (cty as text) is 'zz cast';
comment on cast (public.cty as text) is 'zz cast, qualified';
comment on collation ccl is 'zz collation';
comment on column ct.b is 'zz column';
comment on column cty.a is 'zz attribute';
comment on constraint ck on ct is 'zz constraint';
comment on constraint cdc on domain cd is 'zz domain constraint';
comment on conversion ccv is 'zz conversion';
comment on database cdb is 'zz database';
comment on domain cd is 'zz domain';
comment on foreign data wrapper cfw is 'zz foreign data wrapper';
comment on foreign table cft is 'zz foreign table';
comment on function cf(int) is 'zz function';
comment on index ci is 'zz index';
comment on language plpgsql is 'zz language';
comment on procedural language sql is 'zz procedural language';
comment on materialized view cmv is 'zz materialized view';
comment on operator === (int, int) is 'zz operator';
comment on operator class coc using btree is 'zz operator class';
comment on operator family cof using btree is 'zz operator family';
comment on policy cpo on ct is 'zz policy';
comment on procedure cp() is 'zz procedure';
comment on routine cf(text) is 'zz routine';
comment on publication cpb is 'zz publication';
comment on role cr1 is 'zz role';
comment on rule cru on ct is 'zz rule';
comment on schema cs is 'zz schema';
comment on sequence csq is 'zz sequence';
comment on server csv is 'zz server';
comment on statistics cs.cst is 'zz statistics';
comment on table ct is 'zz table';
comment on tablespace pg_default is 'zz tablespace';
comment on text search configuration ctc is 'zz text search configuration';
comment on trigger ctr on ct is 'zz trigger';
comment on type cen is 'zz type';
comment on view cv is 'zz view';
-- built-in objects
comment on access method btree is 'zz access method';
comment on aggregate sum(int) is 'zz aggregate';
comment on cast (int4 as int8) is 'zz cast';
comment on collation "C" is 'zz collation';
comment on column pg_class.relname is 'zz column';
comment on function pg_catalog.length(text) is 'zz function';
comment on operator +(int, int) is 'zz operator';
comment on operator class int4_ops using btree is 'zz operator class';
comment on operator family integer_ops using btree is 'zz operator family';
comment on type int4 is 'zz type';
comment on schema public is null;
-- errors
comment on foo x is 'y';
comment on table ct 'x';
comment on operator ++++ (int) is 'x';
comment on table cv is 'x';
comment on view ct is 'x';
comment on index ct is 'x';
comment on sequence ct is 'x';
comment on materialized view ct is 'x';
comment on foreign table ct is 'x';
comment on column ci.b is 'x';
comment on column csq.last_value is 'x';
comment on table nope is 'x';
comment on column ct.nope is 'x';
comment on constraint nope on ct is 'x';
comment on procedure cf(int) is 'x';
comment on function cp() is 'x';
comment on aggregate cf(int) is 'x';
comment on aggregate nope(*) is 'x';
comment on aggregate nope(int) is 'x';
comment on function nope(int) is 'x';
comment on procedure nope(int) is 'x';
comment on routine nope(int) is 'x';
comment on access method nope is 'x';
comment on cast (int as cty) is 'x';
comment on conversion nope is 'x';
comment on database nope is 'x';
comment on event trigger nope is 'x';
comment on language nope is 'x';
comment on operator ==== (int, int) is 'x';
comment on operator class nope using btree is 'x';
comment on operator class coc using nope is 'x';
comment on operator family nope using btree is 'x';
comment on publication nope is 'x';
comment on subscription nope is 'x';
comment on role nope is 'x';
comment on statistics nope is 'x';
comment on tablespace nope is 'x';
comment on text search configuration nope is 'x';
comment on text search dictionary nope is 'x';
comment on text search parser nope is 'x';
comment on text search template nope is 'x';
comment on transform for int language sql is 'x';
comment on type nope is 'x';
set role cr1;
comment on role cr2 is 'x';
comment on database cdb is 'x';
comment on language sql is 'x';
comment on tablespace pg_default is 'x';
comment on table ct is 'x';
comment on operator + (int, int) is 'x';
comment on aggregate sum(int) is 'x';
comment on publication cpb is 'x';
comment on access method cam is 'x';
reset role;
-- a transaction that rolls back, a savepoint, a change, a removal
begin; comment on table ct is 'gone'; comment on role cr1 is 'gone'; rollback;
begin; savepoint s; comment on view cv is 'gone'; rollback to s; comment on index ci is 'zz index 2'; commit;
comment on column ct.a is 'x'; comment on column ct.a is null;
comment on column ct.a is 'y'; comment on column ct.a is '';
select classoid::regclass, objsubid, description from pg_description where description ~ '^(zz|gone|x|y)' order by 1, 3, 2;
select classoid::regclass, description from pg_shdescription where description ~ '^(zz|gone|x|y)' order by 1, 2;
\restart
\c csrc
select classoid::regclass, objsubid, description from pg_description where description ~ '^(zz|gone|x|y)' order by 1, 3, 2;
select classoid::regclass, description from pg_shdescription where description ~ '^(zz|gone|x|y)' order by 1, 2;
select obj_description('ct'::regclass), col_description('ct'::regclass, 1), col_description('ct'::regclass, 2), obj_description('public'::regnamespace), obj_description('pg_catalog'::regnamespace);
select obj_description('int4'::regtype, 'pg_type'), obj_description('int8'::regtype, 'pg_type'), obj_description('+(int,int)'::regoperator, 'pg_operator');
select shobj_description(oid, 'pg_database') from pg_database where datname in ('cdb', 'template1', 'postgres') order by datname;
-- a copy of a database takes its comments along
create database csrc2;
\c csrc2
create schema cs; create table ct(a int constraint ck check (a > 0), b text, primary key (a)); create index ci on ct(b); create view cv as select a from ct;
create materialized view cmv as select a, b from ct; create sequence csq; create procedure cp() language sql as 'select 1';
create function ctf() returns trigger language plpgsql as 'begin return new; end'; create rule cru as on insert to ct do also nothing;
create trigger ctr before insert on ct for each row execute function ctf(); create policy cpo on ct;
create foreign data wrapper cfw; create server csv foreign data wrapper cfw;
comment on column ct.b is 'zz column'; comment on constraint ck on ct is 'zz constraint'; comment on constraint ct_pkey on ct is 'zz constraint, primary key';
comment on foreign data wrapper cfw is 'zz foreign data wrapper'; comment on server csv is 'zz server'; comment on function ctf() is 'zz function'; comment on procedure cp() is 'zz procedure';
comment on index ci is 'zz index'; comment on table ct is 'zz table'; comment on view cv is 'zz view'; comment on column cv.a is 'zz column, view'; comment on materialized view cmv is 'zz mat';
comment on sequence csq is 'zz sequence'; comment on schema cs is 'zz schema'; comment on policy cpo on ct is 'zz policy'; comment on rule cru on ct is 'zz rule'; comment on trigger ctr on ct is 'zz trigger';
comment on type int4 is 'zz type'; comment on schema public is null;
\c postgres
create database cdb2 template csrc2;
\c cdb2
select classoid::regclass, objsubid, description from pg_description where description ~ '^zz (function|procedure|routine|server|foreign|operator$|column|index|mat|seq|table|view|constraint|trigger|policy|rule|schema)' and objoid >= 16384 order by 1, 3, 2;
select obj_description(23, 'pg_type'), obj_description(2200, 'pg_namespace');
comment on table ct is 'in the copy';
\c csrc2
select obj_description('ct'::regclass);
\c csrc
select obj_description('ct'::regclass);
-- a dropped object loses its comments
drop table ct cascade;
drop function cf(int); drop function cf(text); drop procedure cp();
drop operator === (int, int); drop operator family cof using btree;
drop type cen; drop domain cd; drop aggregate cs.cag(int); drop schema cs cascade; drop publication cpb; drop foreign data wrapper cfw cascade;
drop cast (cty as text); drop type cty; drop collation ccl; drop conversion ccv; drop text search configuration ctc; drop access method cam;
drop sequence csq; drop role cr1; drop database cdb;
select count(*) from pg_opclass where opcname = 'coc';
select classoid::regclass, objsubid, description from pg_description where description ~ '^zz' and objoid >= 16384 order by 1, 3, 2;
select classoid::regclass, description from pg_shdescription where description ~ '^zz' order by 1, 2;
\restart
\c csrc
select classoid::regclass, objsubid, description from pg_description where description ~ '^zz' order by 1, 3, 2;
select classoid::regclass, description from pg_shdescription where description ~ '^zz' order by 1, 2;
\c cdb2
select obj_description('ct'::regclass), obj_description('cv'::regclass), obj_description('cmv'::regclass), obj_description('csq'::regclass), col_description('ct'::regclass, 2), obj_description('cs'::regnamespace);
\c postgres
select obj_description(oid) from pg_event_trigger where evtname = 'cet';
drop event trigger cet;
select count(*) from pg_description where description ~ '^zz event';
