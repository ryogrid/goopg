-- Constants in the target lists, and DISTINCT with them.
create table ckl_t (a int, b int);
explain (verbose, costs off) select 'x'::text, a from ckl_t order by a;
explain (verbose, costs off) select 'x'::text, 'y'::name, '2020-01-01'::date, a, count(*) from ckl_t group by a order by a;
explain (verbose, costs off) select distinct 'x'::text, a from ckl_t order by a;
explain (verbose, costs off) select 'x'::text || 'y', a, 'x'::varchar(3) from ckl_t order by a limit 3;
insert into ckl_t select i, i % 3 from generate_series(1, 10) i;
explain (verbose, costs off) select distinct 'x'::text, 5, a from ckl_t order by a;
explain (verbose, costs off) select distinct 'x'::text, 5, a from ckl_t limit 3;
set enable_hashagg = off;
explain (verbose, costs off) select distinct 'x'::text, 5, a from ckl_t order by a;
explain (verbose, costs off) select distinct 'x'::text, 5, a from ckl_t limit 3;
explain (verbose, costs off) select distinct on (a) 'x'::text, 5, a from ckl_t limit 3;
explain (verbose, costs off) select distinct 5, a from ckl_t order by a;
explain (verbose, costs off) select distinct a, 5 from ckl_t order by a;
explain (verbose, costs off) select distinct a, b from ckl_t order by a;
explain (verbose, costs off) select distinct b, a from ckl_t order by a;
explain (verbose, costs off) select distinct b, a from ckl_t where b = 1 order by a;
explain (verbose, costs off) select distinct b, a from ckl_t where b = 1 order by b, a desc;
