-- A sort keeps the place of each row.
create table t(a int, b int); insert into t select i/2,i from generate_series(1,20000) i; create index on t(a); analyze t;
explain (costs off) select ctid, a from t order by a, b limit 3;
select ctid, a from t order by a, b limit 3;
select ctid, a from (select ctid, a, b from t order by a, b limit 5) s order by a desc, b desc;
-- the bounded sort of a large group
create table g(a int, b int); insert into g select i/5000, 10000-i from generate_series(1,20000) i; create index on g(a); analyze g;
set enable_seqscan = off;
explain (costs off) select ctid, a, b from g order by a, b limit 3;
select ctid, a, b from g order by a, b limit 3;
select ctid, a, b from g order by a, b offset 4998 limit 4;
