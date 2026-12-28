-- CREATE CAST with functions over types of a schema that search_path does not have.
create schema s1;
create type s1.e as enum ('a');
create type s1.c as (x int);
create domain s1.d as int;
create table s1.t (x int);
create type s1.r as range (subtype = int);
create function s1.fe(int) returns s1.e language sql as $$ select 'a'::s1.e $$;
create function s1.fc(int) returns s1.c language sql as $$ select row($1)::s1.c $$;
create function s1.fr(int) returns s1.r language sql as $$ select s1.r($1, null) $$;
create function s1.ft(int) returns s1.t language sql as $$ select row($1)::s1.t $$;
create function s1.ei(s1.e) returns int language sql as 'select 7';
create function s1.ci(s1.c) returns int language sql as 'select ($1).x';
create cast (int as s1.e) with function s1.fe(int);
create cast (int as s1.c) with function s1.fc(int);
create cast (int as s1.r) with function s1.fr(int);
create cast (int as s1.t) with function s1.ft(int);
create cast (s1.e as int) with function s1.ei(s1.e);
create cast (s1.c as int) with function s1.ci(s1.c);
select 1::s1.e, 2::s1.c, 3::s1.r, 4::s1.t, 'a'::s1.e::int, row(5)::s1.c::int;
create schema s2;
create type s2.e2 as enum ('q');
create cast (int as s2.e2) with function s1.fe(int);
create type public.c3 as (y int);
create cast (int as public.c3) with function s1.fc(int);
\restart
select 1::s1.e, 2::s1.c, 3::s1.r, 4::s1.t, 'a'::s1.e::int, row(5)::s1.c::int;
drop cast (int as s1.e);
select 1::s1.e;
