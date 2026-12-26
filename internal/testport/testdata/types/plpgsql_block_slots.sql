-- Variables of nested blocks and loops keep their values and names apart.
do $$ declare r record; x int; begin for i in 1..2 loop select 1 as a, i as b into r; end loop; raise notice '% %', r.a, r.b; x := 5; for i in 1..1 loop x := i; end loop; raise notice '% % %', r.a, r.b, r; end $$;
do $$ declare r record; begin for k in 1..2 loop for i in 1..2 loop declare y int := i*10; begin y := y+1; raise notice '% %', i, y; end; end loop; end loop; end $$;
do $$ declare r record; s record; begin for k in 1..2 loop for i in 1..2 loop declare y int := i*10; z text := 'z'; begin y := y+1; select i as a, y as b into r; end; end loop;  select 7 as u, 8 as v into s; raise notice '% % %', r.a, r.b, s.u; end loop; end $$;
do $$ declare a record; a_b record; begin select 1 as b_c into a; select 2 as c into a_b; raise notice '% %', a.b_c, a_b.c; end $$;
do $$ declare r record; begin select 1 as a into r; select 2 as b into r; raise notice '%', r.b; raise notice '%', r.a; end $$;
create function out_hidden(out x int) language plpgsql as $$ begin x := 1; declare x int := 5; begin x := 6; return; end; end $$;
select out_hidden();
drop function out_hidden();
