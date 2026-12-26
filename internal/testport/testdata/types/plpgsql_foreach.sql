\set VERBOSITY terse
create type xyt as (x int, y numeric);
create function fe1(anyarray) returns void language plpgsql as $$ declare x int; begin foreach x in array $1 loop raise notice '%', x; end loop; raise notice 'found %', found; end $$;
select fe1(array[1,2,3]); select fe1(array[[1,2],[3,4]]); select fe1('{}'::int[]); select fe1(null::int[]); select fe1(array[1,null]);
do $$ declare x int[]; begin foreach x slice 1 in array array[1,2,3] loop raise notice '%', x; end loop; foreach x slice 1 in array array[[1,2],[3,4]] loop raise notice '%', x; end loop; foreach x slice 2 in array array[[1,2],[3,4]] loop raise notice '%', x; end loop; end $$;
do $$ declare x int[]; begin foreach x slice 3 in array array[[1,2],[3,4]] loop raise notice '%', x; end loop; end $$;
do $$ declare x int; begin foreach x slice 1 in array array[1] loop end loop; end $$;
do $$ declare x int[]; begin foreach x in array array[1] loop end loop; end $$;
do $$ declare x int; begin foreach x in array 5 loop end loop; end $$;
do $$ declare r record; begin foreach r in array array[row(10,20)::xyt,row(40,69)::xyt] loop raise notice '% %', r.x, r; end loop; end $$;
do $$ declare x int; y numeric; begin foreach x, y in array array[(10,20),(40,69)]::xyt[] loop raise notice '% %', x, y; end loop; end $$;
do $$ declare r xyt[]; begin foreach r slice 1 in array array[[(10,20),(40,69)],[(35,78),(88,76)]]::xyt[] loop raise notice '%', r; end loop; end $$;
do $$ declare r record; begin foreach r in array array[1,2] loop raise notice '%', r; end loop; end $$;
do $$ declare x text; begin foreach x in array array['a b','c,d',null,'"q"'] loop raise notice '[%]', x; continue when x = 'c,d'; exit when x is null; end loop; raise notice '%', found; end $$;
do $$ declare x int; begin foreach x in array array['1','z'] loop raise notice '%', x; end loop; end $$;
do $$ declare d date; begin foreach d in array array[date '2020-01-01', '2020-02-03'] loop raise notice '%', d + 1; end loop; end $$;
do $$ begin for i in 1..0 loop end loop; raise notice '%', found; for i in 1..3 loop exit; end loop; raise notice '%', found; perform 1 where false; for r in 1..2 loop raise notice 'in %', found; end loop; raise notice '%', found; end $$;
do $$ declare r record; begin for r in select 1 where false loop end loop; raise notice '%', found; for r in select 1 loop perform 1 where false; end loop; raise notice '%', found; end $$;
