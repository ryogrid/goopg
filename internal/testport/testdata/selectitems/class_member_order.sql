-- The members of an equivalence class are in the order of the FROM items that have the conditions.
create table eoa (id int, v int); create table eob (id int, v int); create table eoc (id int, v int);
insert into eoa select i, i % 10 from generate_series(1, 100) i; insert into eob select i, i % 10 from generate_series(1, 100) i; insert into eoc select i, i % 10 from generate_series(1, 100) i; vacuum analyze eoa, eob, eoc;
set max_parallel_workers_per_gather = 0; set enable_hashjoin = off; set enable_mergejoin = off; set enable_memoize = off;
explain (costs off) select 1 from eoa a join (select b.v from eob b, eoc c where b.v = c.v) s on a.v = s.v;
explain (costs off) select 1 from eoa a, (select b.v from eob b join eoc c on b.v = c.v) s where a.v = s.v;
explain (costs off) select 1 from eoa a join eob b on a.v = b.v join eoc c on c.v = b.v;
explain (costs off) select 1 from eoa a join (eob b join eoc c on c.v = b.v) on a.v = b.v;
explain (costs off) select 1 from eoa a join eob b on true join eoc c on a.v = b.v where c.v = b.v;
explain (costs off) select 1 from eoa a join (select b.v from eob b where exists (select 1 from eoc c where b.v = c.v and b.id > c.id)) s on a.v = s.v join eoc d on d.v = a.v where a.id = 3;
explain (costs off) select 1 from eoa a join (select b.v, b.id from eob b where exists (select 1 from eoc c where b.v = c.v and b.id > c.id)) s on a.v = s.v where a.id = 3 and s.id < 5;
-- The equalities follow the other conditions of a join.
explain (costs off) select 1 from eoa a join eob b on a.v = b.v and a.id > b.id;
explain (costs off) select 1 from eoa a join eob b on a.id > b.id and a.v = b.v;
explain (costs off) select 1 from eoa a where exists (select 1 from eob b where a.v = b.v and a.id > b.id);
explain (costs off) select 1 from eoa a left join eob b on a.v = b.v and a.id > b.id;
explain (costs off) select 1 from eoa a full join eob b on a.v = b.v and a.id = b.id;
explain (costs off) select 1 from eoa a left join eob b on a.v = b.v and a.id > b.id and a.id = b.id and a.v < 5;
explain (costs off) select 1 from eoa a where not exists (select 1 from eob b where a.v = b.v and a.id > b.id);
explain (costs off) select 1 from eoa a left join eob b on a.v = b.v and a.id > b.id where b.id is null;
reset enable_hashjoin;
explain (costs off) select 1 from eoa a left join eob b on a.v = b.v and a.id > b.id;
explain (costs off) select 1 from eoa a left join eob b on a.v = b.v and a.id > b.id and a.id + b.v = b.id;
