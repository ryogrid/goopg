-- What DROP SCHEMA and DROP TABLE refuse, report and take along.
create table a (id int primary key);
create table b (a_id int references a);
drop table a;
drop table a cascade;
\d b
create schema s1;
create table s1.p (id int primary key);
create table c (p_id int references s1.p);
create sequence s1.sq;
create table d (x int default nextval('s1.sq'));
create type s1.ty as (x int);
create type s1.en as enum ('a','b');
create domain s1.dom as int;
create table e (x int, y s1.ty, z s1.en, w s1.dom);
create function s1.f(int) returns int language sql immutable as 'select $1';
create table g (x int, check (s1.f(x) > 0));
create index gi on g (s1.f(x));
create view v as select s1.f(x) from g;
create statistics s1.st on x, y from e;
create aggregate s1.agg(int) (sfunc = int4pl, stype = int);
create operator s1.+++ (leftarg = int, rightarg = int, function = int4pl);
create collation s1.co (locale = 'C');
create view v2 as select id from s1.p;
create table s1.part (a int) partition by range (a);
create table part1 partition of s1.part for values from (1) to (2);
create table s1.ser (a serial, b int unique);
create materialized view s1.mv as select * from s1.ser;
create table h () inherits (s1.ser);
drop schema s1;
drop schema s1 restrict;
drop schema s1 cascade;
\d d
\d e
\d g
\d c
select relname from pg_class where relnamespace = 2200 order by 1;
create schema s2;
create table s2.t (a int);
create schema s3;
create function s3.ff() returns int language sql as 'select 1';
drop schema s2, s3;
drop schema s2, s3 cascade;
create schema s4;
create table s4.a (a int);
create view s4.b as select * from s4.a;
begin;
drop schema s4 cascade;
rollback;
select * from s4.b;
drop schema s4 cascade;
create schema s5;
drop schema s5;
drop schema s5;
drop schema if exists s5;
create table ra (id int primary key); create table rb (a int references ra); create table rc (id int primary key, a int references rc);
drop table rc;
drop table ra, rb;
create table pa (id int primary key) partition by range (id); create table pa1 partition of pa for values from (0) to (10); create table pb (x int references pa) partition by range (x); create table pb1 partition of pb for values from (0) to (10);
drop table pa;
drop table pa cascade;
\d pb1
\d pb
drop table pb;
create table qa (id int primary key); create table qb (a int references qa, b int constraint qq references qa); create view qv as select * from qa;
drop table qa;
begin; drop table qa cascade; rollback;
insert into qb values (1);
drop table qa cascade;
insert into qb values (1);
create schema s7; create table s7.a (id serial primary key, b int unique check (b > 0)); create table s7.b (a int references s7.a); create index on s7.b ((a+1)); create sequence s7.o owned by s7.a.b; create function s7.tf() returns trigger language plpgsql as 'begin return new; end'; create trigger tt before insert on s7.a for each row execute function s7.tf(); create policy pp on s7.a using (true); create function s7.c(int) returns bool language sql immutable as 'select true'; alter table s7.b add check (s7.c(a)); create view s7.v as select * from s7.a, s7.b;
drop schema s7;
drop schema s7 cascade;
select count(*) from pg_class where relnamespace not in (select oid from pg_namespace);
select count(*) from pg_proc where pronamespace not in (select oid from pg_namespace);
select count(*) from pg_type where typnamespace not in (select oid from pg_namespace);
select count(*) from pg_constraint where connamespace not in (select oid from pg_namespace);
create schema s8; create operator s8.=== (leftarg = int, rightarg = int, function = int4eq); create operator class s8.oc for type int using btree as operator 1 <, operator 2 <=, operator 3 =, operator 4 >=, operator 5 >, function 1 btint4cmp(int, int);
drop schema s8;
drop schema s8 cascade;
create schema s9; create table s9.t (a int); create schema s10; create view s10.v as select * from s9.t; create type s10.ct as (a int); create table s9.u (x s10.ct);
drop schema s10;
drop schema s9, s10 cascade;
create schema s11; create domain s11.d as int check (value > 0); create domain s11.dd as s11.d; create table td (a s11.dd);
drop schema s11;
drop schema s11 cascade;
\d td
\restart
select nspname from pg_namespace where nspname like 's%' order by 1;
select relname from pg_class where relnamespace = 'public'::regnamespace order by 1;
select conname from pg_constraint where connamespace = 'public'::regnamespace and contype <> 'n' order by 1;
create schema s1; create table s1.p (id int primary key); create type s1.ty as (x int); create sequence s1.sq;
