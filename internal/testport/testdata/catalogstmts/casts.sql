-- CREATE CAST and DROP CAST, in two databases that use the same names.
create type c1 as (x int, y int); create type c2 as (x int, y int); create type e1 as enum ('a', 'b'); create type e2 as enum ('a', 'b'); create type r1 as range (subtype = int);
create function c12(c1) returns c2 language sql as 'select row(($1).x, ($1).y)::c2';
create cast (c1 as c2) with function c12(c1);
create cast (c1 as c2) with function c12(c1);
create cast (c2 as c1) without function;
create cast (e1 as e2) without function;
create cast (int4[] as int8[]) without function;
create cast (int4range as r1) without function;
create cast (text as c1) without function;
create cast (int4 as int8) without function;
create cast (int4 as float4) without function;
create cast (int4 as date) without function;
create cast (c1 as text) with inout as assignment;
create cast (c2 as c1) with function nope(c2);
create cast (c2 as c1) with function nope;
create cast (c2 as c1) with function c12(c1);
create cast (int4 as e1) with function c12(c1);
create cast (int as date) with function make_date(int, int, int);
create cast (timestamp(3) with time zone as interval) with function age(timestamptz);
create cast (c2);
create function ei(e1) returns int language sql as 'select 7'; create cast (e1 as int) with function ei(e1) as implicit;
create function ie(int) returns e1 language sql as $$select 'b'::e1$$; create cast (int as e1) with function ie(int) as assignment;
create table dt (a int); create function ft() returns bigint language sql begin atomic select count(*) from dt; end;
create database castother template template0;
\c castother
create type c1 as (x int, y int); create type c2 as (x int, y int);
create function c12(c1) returns c2 language sql as 'select row(($1).x * 10, ($1).y)::c2'; create cast (c1 as c2) with function c12(c1) as assignment; create cast (int[] as c1) with inout; comment on cast (c1 as c2) is 'other';
create table dt (a int); create function ft() returns bigint language sql begin atomic select count(*) from dt; end;
\c postgres
\restart
select castsource::regtype, casttarget::regtype, castfunc::regprocedure, castcontext, castmethod from pg_cast where oid >= 16384 and castsource <> 'r1'::regtype order by 1, 2;
drop function ei(e1);
drop function ei(e1) cascade;
drop type c2;
drop type c2 cascade;
begin; drop type e1 cascade; rollback;
drop cast (int as e1);
drop cast (int as e1);
select castsource::regtype, casttarget::regtype, castfunc::regprocedure from pg_cast where oid >= 16384 and castsource <> 'r1'::regtype order by 1, 2;
drop table dt cascade;
\c castother
select ft();
select castsource::regtype, casttarget::regtype, castfunc::regprocedure, castcontext, castmethod, obj_description(oid, 'pg_cast') from pg_cast where oid >= 16384 order by 1, 2;
drop cast (int4[] as c1);
drop cast (integer[] as c1);
