-- DDL and functions with a type of the user that has the name of a built-in type
create schema s2;
create type public.int4 as (a int, b text);
create type s2.box as enum ('q', 'a', 'z');
create type public."integer" as (x text);
create domain s2.text as varchar(3) default 'ab';
create table s2.point(p int, q int);
create type public.numrange as range (subtype = text);
create type public.line;
create type int4;
create type public.int4 as (z int);
create table t(id int primary key, a public.int4, b s2.box, c s2.text, d s2.point, e public.numrange, f public."integer", g public.int4[], h s2.box[], i s2.text[]);
insert into t values (1, '(1,x)', 'q', default, '(1,2)', '[a,c)', '(yy)', '{"(1,p)","(2,q)"}', '{z,q}', '{abc,d}'), (2, row(2, 'y'), 'a', 'xyz', row(3, 4), public.numrange('b', 'd'), row('zz'), array[row(3, 'r')::public.int4], array['a', 'z']::s2.box[], null);
insert into t(id, c) values (3, 'abcd');
insert into t(id, b) values (3, 'nope');
insert into t(id, i) values (3, '{abcd}');
\d t
select * from t order by b;
select * from t where b > 'q' order by b desc;
select max(b), min(b) from t;
create index on t(b);
create index on t(a);
set enable_seqscan = off;
select id from t where b = 'a';
select id from t where a = row(1, 'x')::public.int4;
reset enable_seqscan;
select (a).a, (a).b, (d).q, (g[1]).b, h[1], i[1], (f).x, lower(e), 'b' <@ e as c from t;
select a::text, b::text, c::text, d::text from t;
create view v as select id, a, b, 'q'::s2.box as k, '(1,2)'::s2.point as p, c::s2.text as c, array['a']::s2.box[] as arr, (a).b as ab, '5'::int4 as five from t where b <> 'z'::s2.box;
select * from v;
\d v
create table t3 as select a, b, d, g from t;
select attname, format_type(atttypid, atttypmod), atttypid::regtype from pg_attribute where attrelid = 't3'::regclass and attnum > 0 order by attnum;
create table t4 (like t including all);
alter table t4 add column z s2.box default 'z', add column y public.int4;
alter table t4 alter column b type text using b::text;
\d t4
insert into t4 select *, 'q', a from t;
select id, b, z, y from t4;
create function o(int4) returns text language sql as $$ select 'builtin' $$;
create function o(public.int4) returns text language sql as $$ select 'user ' || ($1).b $$;
create function o(s2.box) returns text language plpgsql as $$ begin return 'box ' || $1; end $$;
create function o(s2.box[]) returns text language plpgsql as $$ begin return 'boxes ' || $1::text; end $$;
create function o(box) returns text language plpgsql as $$ begin return 'geo ' || $1::text; end $$;
select o(1), o(a), o(b), o(h), o('(1,1),(0,0)'::box) from t;
\df o
select 'o(public.int4)'::regprocedure, 'public.int4'::regtype, 'int4'::regtype, 'public.int4'::regtype::oid = 'int4'::regtype::oid, 's2.box[]'::regtype, to_regtype('s2.point');
select pg_get_functiondef('o(s2.box)'::regprocedure);
prepare p1(public.int4, s2.box) as select $1, $2, pg_typeof($1), pg_typeof($2);
execute p1('(7,seven)', 'z');
select name, parameter_types, result_types from pg_prepared_statements;
copy t(id, a, b, c, d) to stdout;
copy t(id, a, b, c) from stdin;
10	(9,nine)	z	new
\.
copy t(id, b) from stdin;
11	bad
\.
select id, a, b, c from t where id = 10;
create cast (public.int4 as s2.box) with function o(public.int4);
create function c1(public.int4) returns s2.box language sql as $$ select case when ($1).a > 1 then 'z' else 'q' end::s2.box $$;
create cast (public.int4 as s2.box) with function c1(public.int4) as assignment;
select a::s2.box from t;
drop cast (public.int4 as s2.box);
select to_jsonb(a), row_to_json(d) from t where id = 1;
select a, count(*) from t group by a order by a;
select t.id, x.id from t join t x on t.b = x.b and t.a = x.a order by 1;
select obj_description('public.int4'::regtype), obj_description('int4'::regtype);
alter type public.int4 add attribute c int cascade;
alter type public.int4 drop attribute c;
alter type s2.box add value 'zz' after 'a';
select enum_range(null::s2.box);
select id, b, a from t order by b, id;
select 'no'::s2.text;
alter type s2.box rename to circle;
alter table s2.point rename to path;
\d t
select id, a, b, d, e from t order by id;
\dT s2.*
\dT public.*
drop type int4;
drop type public.int4;
drop type s2.circle cascade;
drop domain s2.text cascade;
\d t
drop table t, t3, t4 cascade;
drop type public.int4 cascade;
drop type public."integer";
\dT public.*
select 5::int4, '1.5'::text;
create type mm as (a int);
create domain mm as text;
create type mm as enum ('a');
create type e1 as enum ('a');
create domain e1 as int;
create type e1 as (a int);
create domain d1 as int;
create type d1 as (a int);
create type d1 as enum ('a');
create type d1 as range (subtype = int4);
