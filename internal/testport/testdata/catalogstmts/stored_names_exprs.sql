-- The names in defaults, constraints, policies, indexes and triggers mean what
-- they meant at CREATE.
create schema se1; create schema se2; create role sn_reader;
create function se1.f(int) returns int language sql immutable as 'select $1 + 1';
create function se2.f(int) returns int language sql immutable as 'select $1 + 1000';
create function public.f(int) returns int language sql immutable as 'select $1 + 5000';
create function se1.ok(int) returns boolean language sql immutable as 'select $1 < 100';
create function se2.ok(int) returns boolean language sql immutable as 'select false';
create sequence se1.sq; create sequence se2.sq start 500;
create table se1.allowed (who text); insert into se1.allowed values ('sn_reader');
create table se2.allowed (who text);
create function se1.trg() returns trigger language plpgsql as $$ begin raise notice 'fired for %', new.w; return new; end $$;
set search_path = se1, public;
create table t (id int default nextval('sq'), v int default f(1), w int, g int generated always as (f(w)) stored, vg int generated always as (abs(w)) virtual,
  constraint w_ok check (ok(w)));
alter table t add column x int default f(2) check (ok(x));
alter table t add column y int; alter table t alter column y set default f(3); alter table t add constraint y_ok check (ok(y));
create schema sd; create domain sd.dom as int default f(4) check (ok(value)); alter domain sd.dom add constraint dom2 check (f(value) > 0);
create function only_g(int) returns int language sql immutable as 'select $1 + 2'; create table tg (a int, g int generated always as (only_g(a)) stored);
create function only_def() returns int language sql as 'select 7'; create table tdef (a int, b int default only_def());
create function only_args(a int default only_def(), b text default lower('ABC')) returns text language sql as 'select $1::text || $2';
create table td (k int, d sd.dom);
create index t_f on t (f(w)); create unique index t_p on t (v, id) where ok(w);
create trigger tr before insert on t for each row when (ok(new.w)) execute function trg();
create policy p on t using (exists (select 1 from allowed where who = current_user) and ok(w)) with check (ok(w));
create statistics st on f(w), v from t;
create table pt (a int) partition by range (f(a));
create table pt1 partition of pt for values from (0) to (100); create table pt2 partition of pt for values from (100) to (10000);
insert into t (w) values (1);
set search_path = se2;
insert into se1.t (w) values (2); insert into se1.t (id, w) values (0, 200); select v, w, g, vg, x, y from se1.t order by w;
insert into se1.td (k) values (1); insert into se1.td values (2, 200); select * from se1.td; select 5::sd.dom;
insert into se1.pt values (5); select tableoid::regclass, * from se1.pt;
update se1.t set w = 3 where id = 2; select w, g from se1.t order by w;
set search_path = se1, public;
select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 't'::regclass order by adnum;
select conname, pg_get_constraintdef(oid) from pg_constraint where conrelid = 't'::regclass and contype = 'c' order by 1;
select pg_get_indexdef('t_f'::regclass), pg_get_indexdef('t_p'::regclass);
select pg_get_partkeydef('pt'::regclass);
select pg_get_statisticsobjdef(oid) from pg_statistic_ext where stxname = 'st';
\restart
set search_path = se2;
insert into se1.t (w) values (4); insert into se1.t (id, w) values (0, 200); select v, w, g, vg, x, y from se1.t order by w;
insert into se1.td (k) values (3); insert into se1.td values (2, 200); select * from se1.td;
insert into se1.pt values (6); select tableoid::regclass, * from se1.pt;
-- renames
alter function se1.f(int) rename to f_new; alter function se1.ok(int) rename to ok_new; alter sequence se1.sq rename to sq_new;
alter table se1.allowed rename to allowed_new; alter function se1.trg() rename to trg_new; alter schema se1 rename to se3;
insert into se3.t (w) values (5); insert into se3.t (id, w) values (0, 200); select v, w, g, vg, x, y from se3.t order by w;
insert into se3.td (k) values (4); insert into se3.td values (2, 200); select * from se3.td;
insert into se3.pt values (7); select tableoid::regclass, * from se3.pt;
set search_path = se3, public;
select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 't'::regclass order by adnum;
select conname, pg_get_constraintdef(oid) from pg_constraint where conrelid = 't'::regclass and contype = 'c' order by 1;
select pg_get_indexdef('t_f'::regclass), pg_get_indexdef('t_p'::regclass);
\restart
set search_path = se2;
insert into se3.t (w) values (6); insert into se3.t (id, w) values (0, 200); select v, w, g, vg, x, y from se3.t order by w;
insert into se3.td (k) values (5); insert into se3.td values (2, 200); select * from se3.td;
insert into se3.pt values (8); select tableoid::regclass, * from se3.pt;
-- a role without rights on the schemas of the functions
alter table se3.t enable row level security; grant usage on schema se3 to sn_reader; grant select, insert on se3.t, se3.td to sn_reader; grant select on se3.allowed_new to sn_reader; grant usage on sequence se3.sq_new to sn_reader;
alter function se3.f_new(int) set schema public; alter function se3.ok_new(int) set schema se2;
set role sn_reader; select w from se3.t order by w; insert into se3.t (w) values (9); insert into se3.td (k) values (6); reset role;
select v, w, g, x, y from se3.t order by w;
-- what is used stays
drop function se3.only_g(int); drop function se3.only_g(int) cascade; select * from se3.tg;
select se3.only_args();
drop index se3.t_f; drop function se2.ok_new(int); drop sequence se3.sq_new; drop table se3.allowed_new; drop function se3.trg_new();
set client_min_messages = warning;
drop table se3.t, se3.td, se3.tdef cascade; drop sequence se3.sq_new; drop schema se3 cascade; drop schema se2 cascade; drop schema sd cascade; drop function public.f(int); drop function if exists public.f_new(int) cascade; drop role sn_reader;
