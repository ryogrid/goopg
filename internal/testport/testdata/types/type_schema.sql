-- errors name a type with its schema if search_path does not have it
create type ue as enum ('foo','bar'); create table t(c ue, d int, a ue[]);
create schema s; create type s.ue2 as enum ('a'); create table t2(c s.ue2); create type comp as (a int); create table t3(c comp);
select * from t where c like 'foo';
select * from t where c = 1;
select -c from t;
select * from t2 where c like 'foo';
set search_path = pg_catalog;
select * from public.t where c not like 'foo';
select * from public.t where a like 'foo';
select * from public.t where c = 1;
select c + 1 from public.t;
select c || c from public.t;
select -c from public.t;
select * from public.t3 where c = 1;
select 'zz'::public.ue;
insert into public.t values ('zz');
begin; declare x cursor for select * from public.t where c like 'foo'; end;
