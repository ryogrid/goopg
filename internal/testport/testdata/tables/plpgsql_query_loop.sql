-- FOR ... IN query LOOP reads the rows while it runs
create table t(id int primary key, v text); insert into t select g, 'v'||g from generate_series(1,130) g;
create sequence s; create table log(x int);
do $$ declare r int; begin for r in with recursive c(n) as (select 1 union all select n+1 from c) select n from c loop exit when r > 2500; end loop; raise notice 'r %', r; end $$;
-- functions of the query run for the rows that are fetched
do $$ declare r record; begin for r in select nextval('s') n from t loop exit; end loop; raise notice '% %', r.n, currval('s'); end $$;
do $$ declare r record; begin for r in select nextval('s') n from t loop exit when r.n >= 25; end loop; raise notice '% %', r.n, currval('s'); end $$;
create function fs() returns int language plpgsql as $$ declare r record; k int := 0; begin for r in select nextval('s') n from t loop k := k+1; exit when k = 12; end loop; return currval('s'); end $$;
select setval('s', 1, false), fs(); select setval('s', 1, false); select fs(); begin; select setval('s', 1, false); do $$ declare r record; begin for r in select nextval('s') n from t loop exit; end loop; raise notice '% %', r.n, currval('s'); end $$; commit;
create function wr(i int) returns int language plpgsql as $$ begin insert into log values (i); raise notice 'wr %', i; return i; end $$;
create function f1() returns bigint language plpgsql as $$ declare r int; begin for r in select wr(id) from t order by id limit 3 loop raise notice 'round % %', r, (select count(*) from log); end loop; return (select count(*) from log); end $$;
select f1(); do $$ declare r int; begin for r in select wr(id) from t where id < 4 loop raise notice 'round % %', r, (select count(*) from log); end loop; end $$;
-- the loop does not see what its body does
create function f2() returns text language plpgsql as $$ declare r record; k int := 0; begin for r in select * from t order by id loop k := k+1; delete from t where id = r.id + 1; insert into t values (r.id + 1000, 'new'); update t set v = v||'x' where id > 125; end loop; return k||' '||(select count(*) from t); end $$;
select f2(); select count(*), max(id), max(v) from t; truncate t; insert into t select g, 'v'||g from generate_series(1,130) g;
create function f3(lim int) returns text language plpgsql as $$ declare r record; k int := 0; begin for r in select id from t where id <= lim loop lim := 5; k := k+1; end loop; return k||' '||lim||' '||found; end $$;
select f3(100);
create function f4(q text, lim int) returns text language plpgsql as $$ declare r record; k int := 0; begin for r in execute q using lim loop lim := 5; k := k+1; q := 'x'; end loop; return k||' '||lim; end $$;
select f4('select id from t where id <= $1', 90);
do $$ declare r record; x int := 7; begin for r in select id from t where id < 0 loop null; end loop; raise notice '% %', r, found; for x in select id from t where id < 0 loop null; end loop; raise notice '% %', x, found; end $$;
do $$ declare a int := 7; b text := 'q'; begin for a, b in select id, v from t where id < 0 loop null; end loop; raise notice '% %', a, b; for a, b in select id, v from t where id < 3 order by id loop end loop; raise notice '% % %', a, b, found; end $$;
-- transaction control in the loop
create table u(id int, k int);
do $$ declare r record; begin for r in select id from t where id < 60 order by id loop insert into u values (r.id, 1); if r.id % 2 = 0 then commit; else rollback; end if; delete from t where id = r.id + 1; end loop; end $$;
select count(*), sum(id) from u; select count(*) from t; truncate u;
create procedure p1() language plpgsql as $$ declare r record; q record; begin for r in select id from t order by id limit 4 loop for q in select g from generate_series(1,3) g loop insert into u values (r.id, q.g); commit; end loop; end loop; end $$;
create procedure p2() language plpgsql as $$ declare r record; begin for r in select nextval('s') n from generate_series(1,20) loop call p1(); exit when r.n > 0; end loop; raise notice '%', currval('s'); end $$;
select setval('s', 1, false); call p2(); select count(*), sum(k) from u;
do $$ declare r record; begin for r in update u set k = k+1 returning k loop commit; end loop; end $$;
do $$ declare r record; begin for r in with x as (update u set k = k+1 returning k) select * from x loop rollback; end loop; end $$;
do $$ declare r record; begin for r in update u set k = k+1 returning k loop exit; end loop; end $$;
select count(*), sum(k) from u;
do $$ declare r record; begin for r in select 1/(3-id) from generate_series(1,5) id loop raise notice '%', r; commit; end loop; end $$;
-- errors behind the first rows
create function f5() returns int language plpgsql as $$ declare r int; begin for r in select 100/(15-g) from generate_series(1,20) g loop raise notice '%', r; end loop; return 1; end $$;
select f5();
create function f6() returns int language plpgsql as $$ declare r int; k int := 0; begin for r in select 100/(15-g) from generate_series(1,20) g loop k := k+1; end loop; return 1; exception when division_by_zero then return k; end $$;
select f6();
create function f7() returns int language plpgsql as $$ declare r int; k int := 0; begin for r in select g from generate_series(1,20) g loop begin k := k + 100/(15-r); exception when division_by_zero then k := k + 1000; end; end loop; return k; end $$;
select f7();
create function f8() returns setof int language plpgsql as $$ declare r int; begin for r in select id from t where id < 20 for update loop update t set v = 'u' where id = r; return next r; end loop; end $$;
select count(*) from f8(); select count(*) from t where v = 'u';
do $$ declare r record; begin for r in values (1,'a'),(2,'b') loop raise notice '%', r; end loop; for r in table u loop raise notice '%', r; exit; end loop; for r in explain (costs off) select 1 loop raise notice '%', r; end loop; for r in show work_mem loop raise notice '%', r is null; end loop; end $$;
do $$ declare r record; begin for r in select id from t order by v, id loop drop table t; end loop; end $$;
do $$ declare r record; q record; begin for r in select g from generate_series(1,3) g loop for q in select r.g * h x from generate_series(1,3) h loop continue when q.x = 2; raise notice '%', q.x; exit when q.x = 4; end loop; end loop; end $$;
drop table t, u, log cascade;
create table t(id int, v text);
do $$ declare r record; begin for r in select id, v from t loop null; end loop; raise notice '% %', r.id is null, r; end $$;
do $$ declare r t; begin r := row(1,'a'); for r in select id, v from t loop null; end loop; raise notice '% %', r.id is null, r; end $$;
do $$ declare r t%rowtype; begin r.id := 4; for r in execute 'select * from t' loop null; end loop; raise notice '% %', r.id is null, r is null; end $$;
do $$ declare x int not null := 3; begin for x in select id from t loop null; end loop; raise notice '%', x; end $$;
