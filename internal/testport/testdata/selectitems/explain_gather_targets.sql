-- What a Gather computes, and the aggregate of a subquery without a node of its own.
create function sp_parallel_restricted(int) returns int as $$begin return $1; end$$ language plpgsql parallel restricted;
create table tenk1 (unique1 int, stringu1 text, x int);
insert into tenk1 select i, i%10, i from generate_series(1,20000) i; analyze tenk1;
set parallel_setup_cost=0; set parallel_tuple_cost=0; set min_parallel_table_scan_size=0; set max_parallel_workers_per_gather=4;
alter table tenk1 set (parallel_workers = 4);
explain (verbose, costs off) select sp_parallel_restricted(unique1) from tenk1 where stringu1 = 'GRPAAA' order by 1;
explain (verbose, costs off) select sp_parallel_restricted(unique1), x from tenk1 where stringu1 = 'GRPAAA' order by 1;
explain (verbose, costs off) select sp_parallel_restricted(unique1), x from tenk1 where stringu1 = 'GRPAAA';
explain (verbose, costs off) select s1, s2, sm from generate_series(1, 3) s1, lateral (select s2, sum(s1 + s2) sm from generate_series(1, 3) s2 group by s2) ss order by 1, 2;
explain (verbose, costs off) select s1, sm from generate_series(1, 3) s1, lateral (select s2, sum(s1 + s2) sm from generate_series(1, 3) s2 group by s2) ss order by 1, 2;
