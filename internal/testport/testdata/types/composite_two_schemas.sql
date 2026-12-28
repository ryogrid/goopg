-- The same composite type in two schemas, as with one schema per tenant.
create schema s; create type c as (a int); create table t (v c); insert into t values (row(1)); create type s.c as (a int);
select row(1)::c, row(2)::s.c, '(3)'::public.c; select '{(1)}'::c[]; select '(1)'::c; insert into t values (row(2)); select (v).a from t;
create table u (v s.c); insert into u values (row(5)); select * from u; create table w (v c); insert into w values (row(6)); select * from w;
create function g(c) returns int language sql as 'select ($1).a'; select g(v) from t; create domain dc as c check ((value).a > 0); select row(1)::dc;
do $$ declare x c; y s.c; begin x.a := 5; y := row(1); raise notice '% %', x, y; end $$;
set search_path = s; select row(1)::c; select row(1)::public.c; set search_path = public; select row(1)::c; select row(1)::s.c;
create schema s2; create type s2.c as (a int); select row(1)::c, row(1)::s.c, row(1)::s2.c; set search_path = s2, s; select row(1)::c;
