-- EXPLAIN shows the casts that parse analysis adds to the arguments of functions and
-- aggregates.
create table t(c1 int, c2 int, c6 varchar(10), n numeric, f float4);
explain (verbose, costs off) select sqrt(c2), sqrt(n), ln(c1), c1/2.5, round(n), power(c1, 2) from t;
explain (verbose, costs off) select c1 from t where sqrt(c2) > 3;
explain (verbose, costs off) select count(*) from t group by sqrt(c2);
explain (verbose, costs off) select c2, percentile_cont(c2/10::numeric) within group (order by c1), percentile_cont(0.5) within group (order by f), percentile_disc(0.5) within group (order by c1) from t group by c2;
explain (verbose, costs off) select percentile_cont(array[0.1,0.5]) within group (order by c1) from t;
explain (verbose, costs off) select c1, rank(c1, c2) within group (order by c1, c2), dense_rank(1.5) within group (order by c1), cume_dist('a') within group (order by c6) from t group by c1, c2;
explain (verbose, costs off) select avg(c1), sum(f), stddev(c1), corr(c1, f), string_agg(c6, ','), array_agg(c1 order by c1 desc nulls last), regr_slope(c1, n), bool_and(c1 > 2), json_agg(c1), max(c6) from t;
explain (verbose, costs off) select length(c6), lower(c6), upper(c6::text), substr(c6, 1, 2), concat(c1, c6), abs(c1), greatest(c1, n), coalesce(c6, 'x'), c6 || 'x', c1 || 'x', to_char(c1, '9'), left(c6, 2), mod(c1, 2), mod(c1, n) from t;
-- an aggregate and a function that a foreign scan computes
create extension postgres_fdw;
create server lo foreign data wrapper postgres_fdw options (dbname 'x', host '127.0.0.1');
create user mapping for public server lo options (user 'postgres');
create foreign table rt(c1 int, c2 int, n numeric, c5 timestamp) server lo options (table_name 'nosuch');
explain (verbose, costs off) select sum(c2/10::numeric) from rt;
explain (verbose, costs off) select c2/10::numeric, sum(c1) from rt group by 1;
explain (verbose, costs off) select c2, sum(c1) from rt group by c2 having sum(c2/10::numeric)>1;
explain (verbose, costs off) select c2, percentile_cont(c2/10::numeric) within group (order by c1), round(n), trunc(n) from rt where c2 < 10 group by c2, n order by c2;
explain (verbose, costs off) select count(c2) w, c2 x, 5 y, 7.0 z from rt group by 2, y, 9.0::int order by 2;
-- a sort by the operator of a user
create operator family my_f using btree;
create function my_cmp(a int, b int) returns int language internal immutable as 'btint4cmp';
create operator public.<^ (leftarg=int4, rightarg=int4, procedure=int4eq);
create operator public.=^ (leftarg=int4, rightarg=int4, procedure=int4lt);
create operator public.>^ (leftarg=int4, rightarg=int4, procedure=int4gt);
create operator class my_ops for type int using btree family my_f as operator 1 public.<^, operator 3 public.=^, operator 5 public.>^, function 1 my_cmp(int, int);
explain (verbose, costs off) select array_agg(c1 order by c1 using operator(public.<^)) from t;
explain (verbose, costs off) select array_agg(c1 order by c1 using operator(public.>^)) from t;
explain (verbose, costs off) select array_agg(c1 order by c1 using operator(public.>^) nulls last), array_agg(c1 order by c1 using >) from t;
explain (verbose, costs off) select c1 from t order by c1 using operator(public.>^) nulls last;
