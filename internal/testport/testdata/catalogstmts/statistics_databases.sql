-- Statistics objects of one name in two databases.
create database st2;
create schema s;
create table t (a int, b int, c int);
create statistics st (ndistinct) on a, b from t;
create statistics s.st3 on a, c from t;
comment on statistics st is 'first';
\c st2
select stxname from pg_statistic_ext;
drop statistics st;
create statistics st on a, b from t;
alter statistics st rename to x;
create schema s;
create table t (a int, b int, c int);
create statistics st (mcv) on b, c from t;
create statistics st on b, c from t;
create statistics if not exists st on b, c from t;
create statistics s.st3 on a, b, c from t;
comment on statistics st is 'second';
alter statistics st set statistics 7;
alter statistics st rename to st3;
alter statistics st3 set schema s;
alter schema s rename to s2;
alter statistics st3 set schema s2;
select stxnamespace::regnamespace, stxname, stxrelid::regclass, stxkind, pg_get_statisticsobjdef(oid), pg_statistics_obj_is_visible(oid), obj_description(oid, 'pg_statistic_ext') from pg_statistic_ext order by 1, 2;
\d t
alter schema public rename to pub;
create table pub.u (a int, b int);
create statistics pub.su on a, b from pub.u;
create index ui on pub.u (a);
create view pub.v as select a from pub.u;
create sequence pub.sq;
create function pub.f() returns int language sql as 'select 1';
create type pub.ty as (x int);
create type pub.en as enum ('a');
create domain pub.dom as int;
create aggregate pub.agg(int) (sfunc = int4pl, stype = int);
create operator pub.+++ (leftarg = int, rightarg = int, function = int4pl);
create collation pub.co from "C";
create table pub.w (y pub.ty, z pub.en, w pub.dom, primary key (w));
insert into pub.w values ('(1)', 'a', 5);
\c postgres
select stxnamespace::regnamespace, stxname, stxrelid::regclass, stxkind, pg_get_statisticsobjdef(oid), pg_statistics_obj_is_visible(oid), obj_description(oid, 'pg_statistic_ext') from pg_statistic_ext order by 1, 2;
\restart
select stxnamespace::regnamespace, stxname, stxrelid::regclass, pg_get_statisticsobjdef(oid) from pg_statistic_ext order by 1, 2;
\c st2
select stxnamespace::regnamespace, stxname, stxrelid::regclass, pg_get_statisticsobjdef(oid) from pg_statistic_ext order by 1, 2;
\d pub.t
\d pub.u
\d pub.w
\df pub.*
\dv pub.*
\ds pub.*
\dT pub.*
\dO pub.*
select *, pub.f(), nextval('pub.sq') from pub.w;
select pub.agg(a), 1 operator(pub.+++) 2 from pub.v;
select nspname from pg_namespace where nspname !~ '^pg_' order by 1;
create schema public;
create table public.t (z int);
\d t
\dt *.*t
drop schema public;
drop table pub.t;
drop schema s2 cascade;
select stxnamespace::regnamespace, stxname, stxrelid::regclass, pg_get_statisticsobjdef(oid) from pg_statistic_ext order by 1, 2;
\c postgres
drop database st2;
select stxnamespace::regnamespace, stxname, stxrelid::regclass, pg_get_statisticsobjdef(oid) from pg_statistic_ext order by 1, 2;
