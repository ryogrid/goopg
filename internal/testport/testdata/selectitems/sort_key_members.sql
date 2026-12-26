-- A sort key is named by the first column of the target list in its equivalence class.
create table skm_a (id int primary key, v int, w text); insert into skm_a select i, i % 10, i from generate_series(1, 1000) i;
create table skm_b (id int primary key, v int, w text); insert into skm_b select i, i % 10, i from generate_series(1, 1000) i; create table skm_c as select id::int8 id, v from skm_a; vacuum analyze skm_a, skm_b, skm_c;
explain (verbose, costs off) select a.v, a.id, b.id from skm_a a, skm_b b where a.v = b.v and a.id < 20 order by b.v;
explain (verbose, costs off) select b.v, a.v from skm_a a, skm_b b where a.v = b.v and a.id < 20 order by a.v desc;
explain (verbose, costs off) select a.w, b.v from skm_a a, skm_b b where a.v = b.v and a.id < 20 order by a.v, b.id;
explain (verbose, costs off) select * from skm_a a, skm_b b where a.v = b.v and a.id < 20 order by b.v, b.id;
explain (verbose, costs off) select b.w, x.* from (select v + 1 k, v, id from skm_a where id < 9) x, skm_b b where x.v = b.v order by b.v, b.id;
explain (verbose, costs off) select c.v, a.v, c.id from skm_c c, skm_a a where c.id = a.v and a.id < 20 order by a.v, c.v;
explain (verbose, costs off) select distinct b.v, a.v from skm_a a, skm_b b where a.v = b.v and a.id < 20 order by a.v;
explain (verbose, costs off) select distinct on (a.v) b.v, a.v, a.w from skm_a a, skm_b b where a.v = b.v and a.id < 20 order by a.v, a.w;
-- not a column that an outer join can set to NULL
explain (verbose, costs off) select a.id, b.v from skm_a a left join skm_b b on a.v = b.v where a.id < 20 order by a.v, b.id;
explain (verbose, costs off) select b.v, b.id from skm_a a left join skm_b b on a.v = b.v where a.id < 20 order by a.v, b.id;
explain (verbose, costs off) select b.v, a.v from skm_a a join skm_b b on a.v = b.v where a.id < 20 order by a.v limit 3;
explain (verbose, costs off) select b.v from skm_a a join skm_b b on a.v = b.v where a.id < 20 order by a.v limit 3 for update of a;
