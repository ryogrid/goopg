-- the workers of an aggregation evaluate no parallel restricted function
create table t as select g a, g%5 b from generate_series(1,100000) g; analyze t;
create function r1(int) returns int language plpgsql parallel restricted as 'begin return $1; end';
create function s1(int) returns int language plpgsql parallel safe as 'begin return $1; end';
create function u1(int) returns int language plpgsql as 'begin return $1; end';
set parallel_setup_cost=0; set parallel_tuple_cost=0; set min_parallel_table_scan_size=0; set max_parallel_workers_per_gather=2;
explain (costs off) select b, sum(r1(a)) from t group by b;
explain (costs off) select b, sum(s1(a)) from t group by b;
explain (costs off) select b, sum(u1(a)) from t group by b;
explain (costs off) select sum(a) filter (where r1(b) > 1) from t;
select b, sum(r1(a)) from t group by b order by b;
