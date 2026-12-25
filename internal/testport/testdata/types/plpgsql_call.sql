\set SHOW_CONTEXT always
create procedure p(a int, inout b int, out c text) language plpgsql as $$ begin b := a + b; c := 'x' || b; end $$;
do $$ declare x int := 5; y text; begin call p(1, x, y); raise notice '% %', x, y; call p(b => x, a => 3, c => y); raise notice '% %', x, y; end $$;
do $$ declare x int := 5; y text; begin call p(1, 7, y); end $$;
do $$ declare x int := 5; y text; begin call p(1, x, 7); end $$;
do $$ declare x int := 5; y text; begin call nosuch(1, x, 7); end $$;
do $$ declare x int := 5; y text; begin call p(1/0, x, y); end $$;
create table t (i int); create procedure c(n int) language plpgsql as $$ begin insert into t values (n); commit; if n > 0 then call c(n - 1); end if; insert into t values (n); rollback; end $$;
call c(2); select * from t; do $$ begin call c(1); insert into t values (10); end $$; select * from t;
create function f() returns void language plpgsql as $$ begin call c(1); end $$; select f();
create table a(i int, j text, k int[]); insert into a values (1, 'x', '{1,2}');
do $$ declare r a; begin select * into r from a; raise notice '%', r; r.i := 5; r.j := 'q'; r.k[2] := 7; raise notice '% % %', r, r.i, r.k; r := row(1, 'b', null); raise notice '% %', r, r.j; for r in select * from a loop raise notice '%', r; r.i := null; raise notice '%', r; end loop; r := null; raise notice '%', r; insert into a values (r.*); insert into a select r.*; end $$;
select * from a;
create function rt2(x a) returns a language plpgsql as $$ begin x.i := 7; return x; end $$; select rt2(a) from a; select (rt2(a)).* from a;
do $$ declare r record; begin select 1 as a, 2 as b into r; r.b := 'x'; end $$;
do $$ declare r record; begin select 1 as a, 2 as b into r where false; raise notice '% %', r, r.a; end $$;
do $$ begin for i in 1.5 .. 2.5 loop raise notice '%', i; end loop; for i in reverse '3' .. 1 by 2.0 loop raise notice '%', i; end loop; end $$;
do $$ declare t text := 'true'; begin if t then raise notice 'a'; end if; if 'f' then raise notice 'b'; end if; while 'no' loop end loop; exit when 'yes'; end $$;
