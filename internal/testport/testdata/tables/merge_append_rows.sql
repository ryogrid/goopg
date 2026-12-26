-- Rows and keys of nested merges stay what they were while the inputs are read on.
create table ma (k int, t text, n numeric) partition by list (k);
create table ma0 partition of ma for values in (0);
create table ma1 partition of ma for values in (1);
create table ma2 partition of ma for values in (2);
create table ma3 partition of ma for values in (3);
insert into ma select g%4, 'text '||(g/4*7919%1003), (g/4*7919%1003)::numeric/7 from generate_series(1,20000) g;
create index on ma (t);
create index on ma (n, t);
analyze ma;
set enable_seqscan=off; set enable_sort=off; set enable_hashagg=off; set max_parallel_workers_per_gather=0;
explain (costs off) select * from ma order by t;
select md5(string_agg(t||n::text||k, ',' order by o)), count(*) from (select *, row_number() over (order by n, t, k) o from ma) s;
select count(*), sum(case when t < l then 1 else 0 end) from (select t, lag(t) over (order by t) l from ma) s;
select t, n, k from ma order by n, t limit 6;
select md5(string_agg(t||n::text, ',')) from (select n, t from ma order by n, t) s;
-- A sorted INTERSECT and EXCEPT keep the keys of a group.
reset all;
set enable_hashagg=off; set enable_indexonlyscan=off; set enable_indexscan=off; set enable_bitmapscan=off;
explain (costs off) select distinct t from ma0 intersect select distinct t from ma2;
select count(*), min(t), max(t) from (select distinct t from ma0 where n < 90 intersect select distinct t from ma3 where n > 50) s;
select count(*), min(t), max(t) from (select distinct t from ma0 where n < 90 intersect all select distinct t from ma3 where n > 50) s;
select count(*), min(t), max(t) from (select distinct t from ma0 where n < 90 except select distinct t from ma3 where n > 50) s;
select count(*), min(t), max(t) from (select distinct t from ma0 where n < 90 except all select distinct t from ma3 where n > 50) s;
