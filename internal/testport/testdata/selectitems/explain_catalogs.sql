-- A scan of a catalog, and what an EXISTS and a hypothetical-set aggregate show.
create table ec_t (a int, b int);
explain (verbose, costs off) select 1 from pg_enum;
explain (verbose, costs off) select enumlabel from pg_enum;
explain (costs off) select e.enumlabel from pg_enum e where e.enumtypid > e.oid;
explain (costs off) select * from pg_authid;
explain (verbose, costs off) select max(enumlabel::text) from pg_enum;
explain (verbose, costs off) select exists(select 1 from pg_enum);
explain (verbose, costs off) select exists(select a from ec_t limit 1 offset 1);
explain (verbose, costs off) select rank(a, b) within group (order by a, b) from ec_t group by a, b;
explain (verbose, costs off) select rank(1, 2, 3) within group (order by a, b, a) from ec_t;
