-- Statements of PL/pgSQL functions, and the settings of the session in them.
\set VERBOSITY terse
do $$ declare a int; b text; begin execute 'select 1, ''x''' into a, b; raise notice '% %', a, b; execute 'select 5' into a, b; raise notice '% %', a, b; execute 'select $1, $2, 9' into a, b using 7, 'q'; raise notice '% %', a, b; execute 'select 1 where false' into a, b; raise notice '% %', a, b; end $$;
do $$ declare a int; b text; begin execute 'select 1 where false' into strict a, b; end $$;
do $$ declare a int; b text; begin execute 'select g, g from generate_series(1,2) g' into strict a, b; end $$;
do $$ declare r text := ''; begin r := r || 'a'; raise notice '[%]', r; end $$;
do $$ declare r text := ''; x varchar(3) = 'ab'; y int default 3; z constant int := 4; w int not null := 5; begin raise notice '[%] % % % %', r, x, y, z, w; end $$;
do $$ declare r record; a numeric(4,1); begin execute 'select 1 as p, 2 as q' into r; raise notice '% %', r.p, r.q; execute 'select 2.55' into a; raise notice '%', a; end $$;
create table big(a int primary key, b int); insert into big select g, g from generate_series(1,2000) g; analyze big;
create function ex(q text) returns setof text language plpgsql as $$ declare r text; begin for r in execute 'explain (costs off) ' || q loop return next r; end loop; end $$;
select ex('select * from big where a = 5'); set enable_indexscan = off; set enable_bitmapscan = off; select ex('select * from big where a = 5'); reset all;
create function ex2() returns setof text language plpgsql as $$ declare r text; begin for r in explain (costs off) select * from big where a = 5 loop return next r; end loop; end $$;
set enable_indexscan = off; set enable_bitmapscan = off; select ex2(); reset enable_indexscan; select ex2(); set enable_seqscan = off; select ex2(); reset all;
create function ex3() returns setof text language plpgsql set enable_indexscan = off set enable_bitmapscan = off as $$ declare r text; begin for r in explain (costs off) select * from big where a = 5 loop return next r; end loop; end $$; select ex3(); show enable_indexscan;
do $$ declare r text; begin set local enable_indexscan = off; set local enable_bitmapscan = off; for r in explain (costs off) select * from big where a = 5 loop raise notice '%', r; end loop; perform set_config('enable_indexscan','on',true); for r in explain (costs off) select * from big where a = 5 loop raise notice '%', r; end loop; end $$;
set random_page_cost = 1000; set enable_bitmapscan = off; select ex2(); select ex('select * from big where a = 5'); explain (costs off) select * from big where a = 5;
reset all;
\set VERBOSITY sqlstate
do $$ declare c constant int := 4; begin c := 5; end $$;
do $$ declare c constant int := 4; begin select 1 into c; end $$;
do $$ declare c constant int := 4; b int; begin execute 'select 1,2' into b, c; end $$;
do $$ declare c constant int := 4; begin declare c int; begin c := 6; raise notice '%', c; end; for c in 1..2 loop raise notice '%', c; end loop; get diagnostics c = row_count; end $$;
do $$ declare c constant int := 4; begin foreach c in array array[1] loop null; end loop; end $$;
do $$ declare c constant int[] := array[4]; begin c[1] := 3; end $$;
\set VERBOSITY terse
do $$ declare c constant text default 'x' || 'y'; n int not null = 3; begin raise notice '% %', c, n; n := 4; begin n := null; exception when null_value_not_allowed then raise notice 'caught % %', sqlerrm, n; end; select null into n; end $$;
\set VERBOSITY sqlstate
do $$ declare n int not null; begin null; end $$;
\set VERBOSITY terse
do $$ declare n int not null := null; begin null; end $$;
do $$ declare a int; b int not null := 1; begin select 7, null into a, b; end $$;
do $$ declare a int; b text; begin for a, b in select g, 'v' || g from generate_series(1,2) g loop raise notice '% %', a, b; end loop; for a, b in execute 'select $1, $2 || ''$1''' using 3, 'z' loop raise notice '% %', a, b; end loop; raise notice '% % %', a, b, found; end $$;
do $$ declare a int; begin for a in execute null loop null; end loop; end $$;
do $$ declare a int; begin execute 'select 5' using 1, 2 into a; raise notice '%', a; execute 'select $1 -- $2' into a using greatest(1, 9); raise notice '%', a; end $$;
do $$ declare r record; begin for r in values (1,2),(3,4) loop raise notice '% %', r.column1, r.column2; end loop; for r in table big limit 1 loop raise notice '%', r; end loop; end $$;
do $$ declare r record; begin select 1 as f, 2 as g into r; select 9 into r.f; raise notice '%', r; end $$;
\set VERBOSITY sqlstate
do $$ begin foo.bar; end $$;
do $$ declare x record; begin x.; end $$;
do $$ declare i int; begin for i in reverse select 1 loop null; end loop; end $$;
do $$ declare i int; j int; begin for i, j in 1..2 loop null; end loop; end $$;
\set VERBOSITY terse
create table tt(a int, b int); create function tf() returns trigger language plpgsql as $$ begin select 5, 6 into new.a, new.b; return new; end $$; create trigger tg before insert on tt for each row execute function tf(); insert into tt values (1,2); select * from tt;
create type ct as (f int, g text);
do $$ declare r record; c ct; a int; begin select 1 as f, 2 as g into r; select 9, 'q', 3.6 into r.f, c.g, a; raise notice '% % % %', r, c, a, r.f; execute 'select 5' into c.f; raise notice '%', c; select 'x' into c.f; end $$;
do $$ declare r record; c ct; a int; begin select 1 into c.nosuch; end $$;
do $$ declare r record; begin select 1 into r.x; end $$;
do $$ declare c ct; begin select 3 into c.f where false; raise notice '%', c; for c.f in select 4 loop raise notice '%', c; end loop; end $$;
\set VERBOSITY sqlstate
create function bad1() returns int language plpgsql as $$ declare c constant int := 1; begin c := 2; return c; end $$;
create procedure bad2() language plpgsql as $$ declare n int not null; begin null; end $$;
set check_function_bodies = off;
create function bad1() returns int language plpgsql as $$ declare c constant int := 1; begin c := 2; return c; end $$;
select bad1();
select proname from pg_proc where proname like 'bad_';
