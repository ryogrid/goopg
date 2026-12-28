-- The one member of a UNION ALL that is left keeps its scan "*SELECT* n" where it is
-- not a plain SELECT without conditions, and is read for no more than what is used.
create schema lms;
set search_path = lms;
set max_parallel_workers_per_gather = 0;
create table a (id int, k int, v int);
create table b (id int, k int, v int);
insert into a select i, i % 3, nullif(i, 4) from generate_series(1, 6) i;
insert into b values (1, 10, 100), (2, 20, null), (5, null, 500);
analyze a, b;
explain (verbose, costs off) select k from (select * from a where v > 2 union all select * from b where false) o;
explain (verbose, costs off) select k from (select * from b where false union all select * from a where v > 2) o;
explain (verbose, costs off) select k from (select * from a where false union all select * from a where v > 2 union all select * from b where false) o where v < 5;
explain (verbose, costs off) select o from (select * from a where v > 2 union all select * from b where false) o;
explain (verbose, costs off) select count(*) from (select * from a where v > 2 union all select * from b where false) o;
explain (verbose, costs off) select * from (select * from a where v > 2 union all select * from b where false) o;
explain (verbose, costs off) select x from (select k from a where v > 2 union all select k from b where false) o(x) where x = 1;
explain (verbose, costs off) select k from (select a.k, b.v from a join b using (id) union all select k, v from b where false) o;
explain (verbose, costs off) select k from (select * from a union all select * from b where false) o;
explain (verbose, costs off) select k from (select k, v from (select * from a offset 0) x union all select k, id from (select * from b offset 0) y) o;
select k from (select * from a where v > 2 union all select * from b where false) o order by 1;
select o from (select * from a where v > 2 union all select * from b where false) o order by 1;
select count(*) from (select * from a where v > 2 union all select * from b where false) o;
select o.k, b.v from (select * from a where v > 1 union all select * from b where false) o join b on o.id = b.id order by 1, 2;
select k from (select k, v from (select * from a offset 0) x union all select k, id from (select * from b offset 0) y) o order by 1;
set client_min_messages = warning;
drop schema lms cascade;
