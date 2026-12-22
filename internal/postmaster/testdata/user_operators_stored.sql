# stored expressions
create schema ops
create function eqq(int,int) returns bool language sql immutable as 'select $1 = $2'
create function addx(int,int) returns int language sql immutable as 'select $1 * 100 + $2'
create function neg3(int) returns int language sql immutable as 'select -3 * $1'
create function textplus(text,int) returns text language sql immutable as 'select $1 || ''+'' || $2::text'
create operator === (leftarg=int, rightarg=int, function=eqq, commutator = ===)
create operator ops.|+| (leftarg=int, rightarg=int, function=addx)
create operator |-| (rightarg=int, function=neg3)
create operator + (leftarg=text, rightarg=int, function=textplus)
create table t(a int, b int, c text)
insert into t values (1,1,'x'),(2,3,'y')
create view v1 as select a, b from t where a === b
create view v2 as select a operator(ops.|+|) b as s, |-| a as n from t
create view v3 as select c + a as cp, a + b as ab from t where a === b or b === a + 2
create view v4 as select a === b as e, |-| a as n from t
create view v5 as select a from t where a === any (array[1,2])
create view tight as select a from t where a===b and |-|3<b
select * from tight
select pg_get_viewdef('tight'::regclass)
select * from v1
select * from v2 order by 1
select * from v3
select * from v4 order by 2
select * from v5 order by 1
select pg_get_viewdef('v1'::regclass)
select pg_get_viewdef('v2'::regclass)
select pg_get_viewdef('v3'::regclass)
select pg_get_viewdef('v4'::regclass)
create materialized view mv as select a === b as e from t
refresh materialized view mv
select * from mv order by 1
create table ck(a int default |-| 5, b int check (b === 3), constraint two check (a === b or a < 0))
insert into ck(b) values (3)
insert into ck values (7,4)
insert into ck values (7,3)
select * from ck
select conname, pg_get_constraintdef(oid) from pg_constraint where conrelid='ck'::regclass order by 1
select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 'ck'::regclass
alter table ck add constraint three check (b === a)
alter table ck add constraint four check (b === 3)
alter table ck alter a set default |-| 1
insert into ck(b) values (3)
select * from ck
create table bad(a int check (a |+| 1))
create table bad(a int check (a operator(ops.|+|) 1))
create table bad(a int check (a =?= 1))
create view bad as select a |+| b from t
create domain dm as int check (value === 5 or value > 10)
select 5::dm
select 6::dm
create table dt(d dm)
insert into dt values (5)
insert into dt values (6)
select pg_get_constraintdef(oid) from pg_constraint where conname='dm_check'
create function tf() returns trigger language plpgsql as $$begin raise notice 'fired %', new.a; return new; end$$
create trigger tr before update on t for each row when (old.a === new.a) execute function tf()
update t set b = b
update t set a = a + 10
select pg_get_triggerdef(oid) from pg_trigger where tgrelid='t'::regclass
create policy p on t using (a === b)
select pg_get_expr(polqual, polrelid) from pg_policy
set search_path = ''
select * from public.v1
select * from public.v3 order by 1
insert into public.ck(b) values (3)
insert into public.ck(a,b) values (1, 9)
select pg_get_viewdef('public.v1'::regclass)
select pg_get_viewdef('public.v3'::regclass)
select pg_get_constraintdef(oid) from pg_constraint where conrelid='public.ck'::regclass order by conname
select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 'public.ck'::regclass
select pg_get_triggerdef(oid) from pg_trigger where tgrelid='public.t'::regclass
select pg_get_constraintdef(oid) from pg_constraint where conname='dm_check'
insert into public.dt values (6)
reset search_path
select a from t order by a using <
select a from t order by a using >
select a from t order by a using ===
select a from t order by a using operator(pg_catalog.>)
select a from t order by a using operator(ops.|+|)
select a from t order by a using =
select a from t order by a using =?=
select a from t order by c using ===
create function ilt(int,int) returns bool language sql immutable as 'select $1 > $2'
create operator <<<< (leftarg=int,rightarg=int,function=ilt)
select a from t order by a using <<<<
create table g(a int, b bool generated always as (a === 1) stored)
insert into g values (1)
select * from g
create index gi on t ((a === b))
create index gp on t(a) where a === b
