\set SHOW_CONTEXT always
create table a(i int, j text, k int[]); 
do $$ declare r a; s record; begin select * into r from a; raise notice '%', r; select * into s from a; raise notice '%', s; for r in select * from a loop end loop; raise notice '%', r; execute 'select 1, 2 where false' into s; raise notice '% %', s, s is null; end $$;
do $$ declare s record; begin for s in select 1 as a, 2 as b loop raise notice '%', s; end loop; raise notice '%', s; s := null; raise notice '%', s; raise notice '%', s.a; end $$;
do $$ declare s record; begin for s in select 1 as a, 2 as b loop raise notice '%', s; end loop; s := row(3, 4); raise notice '% %', s, s.f1; raise notice '%', s.a; end $$;
do $$ declare r a; begin insert into a values (5, 'x') returning * into r; r := row(8, 'n', null); insert into a values (r.*); insert into a select (r).*; r := null; insert into a values (r.*); end $$; select * from a;
