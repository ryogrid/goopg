-- IS [NOT] DISTINCT FROM in EXPLAIN, with a literal NULL, and computed merge keys
create table t (a int, b int); create table u (a int, b int);
insert into t select g, g from generate_series(1,2000) g; insert into u select * from t; analyze t; analyze u;
explain (costs off) select t.b from t, u where t.a is not distinct from u.a;
explain (costs off) select t.b from t where a is not distinct from b and not (a is distinct from 3) and a is not distinct from null;
explain (costs off) select t.b from t where not (a is not distinct from b) or a is distinct from 3;
explain (verbose, costs off) select a is not distinct from b, not (a is distinct from b) from t;
explain (costs off) select t.b from t where (a, b) is not distinct from (1, 2);
create type ct as (x int, y int);
create table w (c ct, i int, s text, ar int[]);
insert into w values (row(null,null), null, null, null), (null, 1, 'a', '{1}');
select c is distinct from null, c is not distinct from null, i is distinct from null, null is not distinct from s, ar is distinct from null, row(null,null) is distinct from null, w is distinct from null from w;
explain (verbose, costs off) select c is distinct from null, i is distinct from null, null is not distinct from s, null is distinct from null, i is distinct from null::int, ar is not distinct from null from w;
set enable_hashjoin = off; set enable_nestloop = off;
explain (costs off) select t.b from t, u where t.a = u.a + 1;
explain (verbose, costs off) select t.b from t, u where t.a = u.a + 1;
explain (costs off) select t.b from t, u where t.a = u.a + 1 and t.b = u.b * 2;
explain (costs off) select t.b from t left join u on t.a = u.a + 1 and t.b < u.b;
