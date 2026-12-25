-- The key of a remote semi join is only fetched if something above reads it, also if the
-- subquery has conditions of its own, and for the partitions of a join.
SET client_min_messages = warning;
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L, use_remote_estimate ''true'')', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER s OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
CREATE SCHEMA r;
create table r.o0 as select g as k, g % 5 as p, g % 7 as d from generate_series(1,2000) g where g % 2 = 0; create table r.o1 as select g as k, g % 5 as p, g % 7 as d from generate_series(1,2000) g where g % 2 = 1;
create table r.l0 as select o.k, n, (o.k + n) % 11 as a, (o.k * n) % 13 as b from r.o0 o, generate_series(1,4) n; create table r.l1 as select o.k, n, (o.k + n) % 11 as a, (o.k * n) % 13 as b from r.o1 o, generate_series(1,4) n;
create index on r.l0(k); create index on r.l1(k); create index on r.o0(k); create index on r.o1(k); analyze r.o0, r.o1, r.l0, r.l1;
create table o(k int, p int, d int) partition by range (k); create table l(k int, n int, a int, b int) partition by range (k);
create foreign table o0 partition of o for values from (minvalue) to (100000) server s options (schema_name 'r', table_name 'o0'); create foreign table o1 partition of o for values from (100000) to (maxvalue) server s options (schema_name 'r', table_name 'o1');
create foreign table l0 partition of l for values from (minvalue) to (100000) server s options (schema_name 'r', table_name 'l0'); create foreign table l1 partition of l for values from (100000) to (maxvalue) server s options (schema_name 'r', table_name 'l1');
analyze o, l;
explain (verbose, costs off) select p from o0 where exists (select * from l0 where l0.k = o0.k and a < b);
explain (verbose, costs off) select p from o0 where k in (select k from l0 where a < b and n > 1);
explain (verbose, costs off) select p, k from o0 where exists (select 1 from l0 where l0.k = o0.k and a < b);
explain (verbose, costs off) select p from o0 where exists (select 1 from l0 where l0.k = o0.k and a < b) and d < 3 order by k;
explain (verbose, costs off) select p from o0 where exists (select 1 from l0 where l0.k = o0.k and a < b) and k + random() > 0;
select count(*), sum(p) from o0 where exists (select * from l0 where l0.k = o0.k and a < b);
select p, count(*) from (select p from o0 where k in (select k from l0 where a < b and n > 1) offset 0) x group by p order by p;
set enable_partitionwise_join = on;
explain (verbose, costs off) select p from o where exists (select * from l where l.k = o.k and a < b);
select sum(p), count(*) from (select p from o where exists (select * from l where l.k = o.k and a < b) offset 0) x;
select sum(p), count(*) from (select p from o0 where not exists (select * from l0 where l0.k = o0.k and a < b) offset 0) x;
