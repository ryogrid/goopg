-- DROP TYPE and DROP DOMAIN with everything that names the type.
create schema sy; create schema os; set search_path = sy;
create type os.mo as enum ('a','b'); create type os.co as (x int); create domain os.dd as int;
create table u(k int, x os.mo, y os.co, z os.dd, w os.mo[]); create view w as select k, x from u; create view w2 as select k from w; create view w3 as select k from u; create view w4 as select u from u;
create function fd(os.dd, os.mo[]) returns int language sql as 'select 1'; create function fr(int) returns os.mo language sql as $$select 'a'::os.mo$$;
create function fdd(a int default 1) returns int language plpgsql as 'begin return a; end'; create table tt(a int default fdd());
create index ui on u(x); create materialized view mv as select x from u; create statistics ss on k, x from u;
drop type os.mo; drop type os.co; drop domain os.dd;
drop type os.mo cascade; select * from w3; select * from w4; select * from w2;
drop domain os.dd cascade; drop type os.co cascade; select * from w3; \d u
drop schema sy cascade; drop schema os cascade;
\restart
create schema sy; create schema os; set search_path = sy;
create type os.mo as enum ('a','b');
create table p(a int, k os.mo) partition by list (k); create table p1 partition of p for values in ('a'); create table c0(k os.mo); create table c1() inherits (c0); create view vc as select k from c1;
create view lit as select 'a'::os.mo as z; create view lit2 as select ('a'::os.mo)::text as z; create table dg(a int, g text generated always as (case when a > 1 then 'x' end) stored); create table df(a int, t text default ('a'::os.mo)::text, check (t <> ('b'::os.mo)::text));
drop type os.mo; drop type os.mo cascade; \d
create type os.ct as (x int); create type os.cu as (y os.ct, z int); create table uc(a os.cu); create cast (os.ct as text) with inout; create domain os.d1 as int; create domain os.d2 as os.d1; create table ud(a os.d2, b os.d1[]);
drop type os.ct, os.cu; drop type os.ct, os.cu; drop type os.ct cascade; \d uc
drop domain os.d1, os.d2; drop type os.d1, os.nosuch; drop domain os.d1 cascade; drop type if exists os.nosuch, os.cu; drop domain if exists os.d1; drop domain os.cu; create type os.r as range (subtype = int4); create table tr(a os.r, b int); drop domain os.r; drop type os.r cascade; \d
drop schema sy cascade; drop schema os cascade;
create schema sy; create schema os; set search_path = sy;
create type os.ct as (x int); create type os.cu as (y os.ct, z int, v os.ct[]); create type cw as (y os.ct);
drop type os.ct; drop type os.ct cascade; \d os.cu
create type e9 as enum ('a'); create function f1() returns e9 language sql as $$select 'a'::e9$$; create table t1(a e9); create function f2(e9) returns int language sql as 'select 1'; create view v1 as select f1() as x; create materialized view mv1 as select a from t1;
drop type e9; drop type e9 cascade;
drop schema sy cascade; drop schema os cascade;
