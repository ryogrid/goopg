-- join_collapse_limit and from_collapse_limit keep the order of joins as written
create table big(id int, k int); create table mid(id int, k int); create table small(id int, k int); create table tiny(id int, k int);
insert into big select i, i%100 from generate_series(1,5000) i; insert into mid select i, i%50 from generate_series(1,500) i; insert into small select i, i from generate_series(1,20) i; insert into tiny select i, i from generate_series(1,2) i; analyze big; analyze mid; analyze small; analyze tiny;
explain (costs off) select * from big join mid on big.id = mid.id join small on small.id = mid.k join tiny on tiny.id = small.k;
set join_collapse_limit = 1;
explain (costs off) select * from big join mid on big.id = mid.id join small on small.id = mid.k join tiny on tiny.id = small.k;
explain (costs off) select * from big join mid on big.id = mid.id left join small on small.id = mid.k join tiny on tiny.id = big.k;
explain (costs off) select * from big join mid on big.id = mid.id where exists (select 1 from tiny where tiny.id = big.k) and mid.k in (select k from small);
explain (costs off) select * from big, mid, small, tiny where big.id = mid.id and small.id = mid.k and tiny.id = small.k;
set join_collapse_limit = 2;
explain (costs off) select * from big join mid on big.id = mid.id join (small join tiny on tiny.id = small.k) on small.id = mid.k;
explain (costs off) select * from big full join mid on big.id = mid.id join small on small.id = mid.k join tiny on tiny.id = small.k;
reset join_collapse_limit;
