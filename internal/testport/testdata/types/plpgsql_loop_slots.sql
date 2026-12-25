-- What is made inside an integer FOR loop is there in its next round.
do $$ declare r record; begin for r in select g a from generate_series(1,2) g loop for i in 1..2 loop declare x int := i*10; begin raise notice '% % %', r.a, i, x; end; end loop; end loop; end $$;
do $$ begin for i in 1..2 loop for j in 1..2 loop declare x int := i*10+j; y text := 'y'||x; begin raise notice '% % % %', i, j, x, y; end; end loop; end loop; end $$;
do $$ declare r record; begin for i in 1..2 loop for r in select g a, 'q' b from generate_series(1,2) g loop declare z record; begin select r.a+i s into z; raise notice '% %', z.s, r.b; end; end loop; end loop; end $$;
do $$ declare r record; x int; begin for i in 1..2 loop select 1 as a, i as b into r; end loop; raise notice '% %', r.a, r.b; x := 5; for i in 1..1 loop x := i; end loop; raise notice '% % %', r.a, r.b, r; end $$;
do $$ declare r record; begin for k in 1..2 loop for i in 1..2 loop declare y int := i*10; begin y := y+1; raise notice '% %', i, y; end; end loop; end loop; end $$;
do $$ declare r record; s record; begin for k in 1..2 loop for i in 1..2 loop declare y int := i*10; z text := 'z'; begin y := y+1; select i as a, y as b into r; end; end loop;  select 7 as u, 8 as v into s; raise notice '% % %', r.a, r.b, s.u; end loop; end $$;
