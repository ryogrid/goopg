-- an expression in a loop is evaluated many times, while records, operators and casts change
do $$ declare r record; n int := 0; m int := 0; begin for i in 1..60 loop if i % 20 = 0 then r := null; else select i as a into r; end if; if r is null then m := m + 1; else n := n + r.a; end if; end loop; raise notice '% %', n, m; end $$;
do $$ declare r record; n int := 0; begin for i in 1..60 loop select i as a into r; r.a := r.a + 1; n := n + r.a; end loop; raise notice '%', n; end $$;
-- the context differs for a plan that PostgreSQL has cached
\set SHOW_CONTEXT never
do $$ declare r record; n int := 0; begin for i in 1..40 loop if i < 30 then select i as a into r; else select i as c into r; end if; n := n + r.a; end loop; end $$;
\set SHOW_CONTEXT errors
do $$ declare n int := 0; k int; begin for i in 1..30 loop k := i; declare k int := 100; begin n := n + k; end; n := n + k; end loop; raise notice '%', n; end $$;
do $$ declare n int := 0; f int := 0; begin for i in 1..60 loop perform 1 where i % 2 = 0; if found and i > 0 then f := f + 1; end if; n := n + 1; end loop; raise notice '% %', n, f; end $$;
create function mypow(int, int) returns int language sql as 'select ($1 ^ $2)::int';
do $$ declare n int; m int := 0; begin for i in 1..60 loop if i = 40 then create operator public.+ (leftarg = int, rightarg = text, function = no_such); end if; end loop; end $$;
do $$ declare n int := 2; s text := ''; begin for i in 1..60 loop if i = 58 then create operator %%% (leftarg = int, rightarg = int, function = mypow); elsif i > 58 then execute 'select $1 %%% 3' into n using n; end if; if i > 56 then s := s || ' ' || (n + i); end if; end loop; raise notice '%', s; end $$;
drop function mypow cascade;
create function bi(boolean) returns text language sql immutable as 'select case when $1 then ''yes'' else ''no'' end';
do $$ declare b boolean := true; t text; s text := ''; begin for i in 1..60 loop if i = 58 then create type bt as (a int); create function tb(bt) returns text language sql as 'select ''cast''::text'; create cast (bt as text) with function tb(bt) as assignment; end if; t := b and i > 0; if i > 56 then s := s || ' ' || t; end if; end loop; raise notice '%', s; end $$;
drop type bt cascade; drop function bi;
create function fac(n int) returns numeric language plpgsql as 'declare r numeric := 1; begin for i in 1..n loop r := r * i; if i = 25 then r := r + fac(i - 5); end if; end loop; return r; end'; select fac(28); drop function fac;
do $$ declare a numeric(5,2) := 1; c char(3) := 'a'; v varchar(2) := 'x'; s text := ''; begin for i in 1..40 loop a := a + 0.126; c := c || 'b'; v := v || ''; if i > 38 then s := s || a || c || v || (c = 'ab') || '|'; end if; end loop; raise notice '%', s; end $$;
do $$ declare a int := 2147483600; begin for i in 1..60 loop a := a + 1; end loop; end $$;
do $$ declare r record; begin for i in 1..60 loop select 60 - i as a into r; if 100 / r.a < 0 then return; end if; end loop; end $$;
create table lt (a int, b text); insert into lt select g, 'v' || g from generate_series(1, 40) g; create function lt_t() returns trigger language plpgsql as 'declare n int := 0; begin for i in 1..30 loop new.a := new.a + 1; n := n + old.a - new.a; end loop; new.b := n; return new; end';
create trigger t before update on lt for each row execute function lt_t(); update lt set a = a where a < 3; select * from lt order by a limit 3; drop table lt; drop function lt_t;
do $$ declare r record; d date; s text := ''; begin for r in select g as a, date '2020-01-01' + g as d, array[g] as arr, 1.5::float4 as f from generate_series(1, 40) g loop if r.a > 38 then s := s || r.d + 1 || r.arr[1] || r.f * 3 || (r.arr || 1)::text; end if; end loop; raise notice '%', s; end $$;
