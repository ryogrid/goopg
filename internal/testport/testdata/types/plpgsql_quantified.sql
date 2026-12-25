do $$ declare a int[] := '{1,2,3}'; i int := 2; r int; begin
  raise notice '% % % % %', i = any(a), i > all(a), i <> all(a), i < any(a), 5 = any(a);
  raise notice '% % %', i in (1,2), i not in (1,2), i = any('{1,2}');
  if i > all(a) then raise notice 'wrong'; end if;
  a := array(select g from generate_series(1,3) g order by g desc); raise notice '%', a;
  for r in select unnest(array(select g from generate_series(1,2) g)) loop raise notice '%', r; end loop;
end $$;
