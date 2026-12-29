-- types of one name in two databases
create database types2;
create type c as (a int, b text); create type e as enum ('a', 'b'); create domain d as int check (value > 0); create type r as range (subtype = int); create domain dd as d; create schema q; create domain q.d as text;
create table t(c c, e e, d d, r r); 
\c types2
\set VERBOSITY terse
create type c as (x text, y int, z int); create type e as enum ('k', 'j'); create domain d as text check (value <> 'no'); create type r as range (subtype = text); create domain dd as d; create schema q; create domain q.d as int check (value > 5);
create table t(c c, e e, d d, r r, dd dd, qd q.d, ea e[], ca c[]);
insert into t values ('(v,2,3)', 'j', 'yes', '[a,b)', 'x', 6, '{k,j}', '{"(a,1,2)"}'), ('(w,2,3)', 'k', 'yes', '[c,d)', 'x', 7, null, null);
select * from t order by e;
select (c).y, (c).z, e > 'k', upper(r), (ca[1]).z, d || 'x', qd + 1 from t order by e;
select 'c'::regtype::oid = (select oid from pg_type where typname = 'c'), 'e'::regtype::oid = (select oid from pg_type where typname = 'e'), 'd'::regtype::oid = (select oid from pg_type where typname = 'd' and typnamespace = 'public'::regnamespace), 'r'::regtype::oid = (select oid from pg_type where typname = 'r'), 'q.d'::regtype::oid = (select oid from pg_type where typname = 'd' and typnamespace = 'q'::regnamespace);
select 'no'::d; select 'no'::dd; select 3::q.d; select 'a'::e; select 5::d; select r('a', 'b'); select 'q'::e;
create function f(x c, y e, z d) returns e language plpgsql as $$ declare v c := x; w e := 'k'; u d; begin v.z := 4; raise notice '% % %', v, w, v.y; u := 'no'; return w; end $$;
create function g(x c, y e, z d, w r) returns c language sql as $$ select ('n', (x).z, 1)::c $$;
select f('(v,2,3)', 'j', 'x'); select g('(v,2,3)', 'j', 'x', '[a,b)'); select (g(c, e, d, r)).x from t;
create view v as select c, e, d, r, 'k'::e k, null::c n, null::d dn from t;
\d v
\dT
create index on t(e); create index on t(c); set enable_seqscan = off; select e from t where e = 'j'; select c from t where c = '(v,2,3)';
prepare p(e, c, d) as select $1, ($2).x, $3; execute p('j', '(1,2,3)', 'l');
copy t(c, e, d) to stdout; copy t(d) from stdin;
no
\.
alter type e rename to e2; drop type r cascade; drop domain d cascade;
