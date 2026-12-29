-- After ALTER SCHEMA RENAME and a restart the routines and aggregates are in the renamed schema.
create schema a;
create type a.en as enum ('x', 'y');
create type a.co as (p int, q a.en);
create type a.rg as range (subtype = int, multirange_type_name = a.mrg);
create domain a.dm as int check (value > 1);
create table a.t (id int, v int, e a.en);
insert into a.t values (1, 1, 'x'), (2, 2, 'y');
create function a.f(int) returns int language sql as 'select $1 + 1';
create function a.h(a.t) returns int language sql as 'select ($1).v';
create function a.fe(a.en, a.rg default '[1,3)') returns a.en language sql as 'select $1';
create aggregate a.ag(int) (sfunc = int4pl, stype = int, initcond = '5');
alter schema a rename to aa;
select aa.f(1), aa.ag(v) from aa.t;
select aa.h(t), aa.fe(e), aa.mrg(aa.rg(1, 5)), 3::aa.dm from aa.t t order by 1;
\restart
select aa.f(1), aa.ag(v) from aa.t;
select aa.h(t), aa.fe(e), aa.mrg(aa.rg(1, 5)), 3::aa.dm from aa.t t order by 1;
select oid::regprocedure, pronamespace::regnamespace from pg_proc where oid >= 16384 and proname <> 'rg' order by oid::regprocedure::text collate "C";
create schema a;
create aggregate a.ag(int) (sfunc = int4mi, stype = int);
select aa.ag(v), a.ag(v) from aa.t;
drop aggregate aa.ag(int);
drop function aa.fe(aa.en, aa.rg);
drop schema a cascade;
