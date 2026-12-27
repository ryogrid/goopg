-- Expressions that only the leader may evaluate: a SubPlan with a foreign scan and a
-- PARALLEL RESTRICTED function, as sort keys of aggregates and in branches of UNION.
\set VERBOSITY terse
create extension postgres_fdw;
do $$ begin execute format('create server s foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for current_user server s options (user 'postgres', password_required 'false');
create table a (id int, k int, v int, s text); insert into a select i, i % 3, i % 4, 's' || i from generate_series(1, 300) i; analyze a;
create table cr (id int, k int, v int); insert into cr select i, i % 3, i % 4 from generate_series(1, 12) i;
create foreign table c (id int, k int, v int) server s options (table_name 'cr');
create function r(int) returns bigint language plpgsql stable parallel restricted as 'begin return (select count(*) from c where k = $1); end';
set min_parallel_table_scan_size = 0; set parallel_setup_cost = 0; set parallel_tuple_cost = 0; set max_parallel_workers_per_gather = 2;
select k, r(k) from a group by k, r(k) order by 1;
select r(k), count(*) from a group by r(k);
select r(k), count(*), count(distinct v) from a group by r(k);
select distinct r(k) from a;
select distinct on (k) k, r(k) from a order by k, r(k);
select count(*), sum(x) from (select r(k) x from a order by r(k), v) q;
select count(*), sum(x) from (select r(k) x from a where v > 1) q;
select sum(r(k)) from a;
select max(x) from (select rank() over (partition by r(k) order by v) x from a) q;
select max(x) from (select rank() over (partition by k order by r(k), v) x from a) q;
select count(*) from a join a b on a.id = b.id and r(a.k) = b.k + 4;
select count(*) from a join a b on a.id = b.id where r(a.k) > b.k;
select r(k) from a union select r(v) from a order by 1;
select k from a group by k having r(k) > 1 order by 1;
select r(k) x from a order by 1 limit 1;
select md5(string_agg(x, '' order by k)) from (select k, string_agg(s, ',' order by r(v), s) x from a group by k) q;
select md5(string_agg(s, ',' order by (select v from c where c.id = a.id % 12 + 1), s)) from a;
select md5(string_agg(x, '' order by v)) from (select v, string_agg(s, ',' order by (select count(*) from c join a b using (id) where b.v = a.k), s) x from a group by v) q;
create function f(int) returns int language plpgsql stable parallel restricted as 'begin return $1; end';
create table g (id int, k int, v int, s text, vc varchar);
insert into g select i, i % 30000, i % 40, 's' || i, 's' || i % 7 from generate_series(1, 60000) i;
analyze g;
explain (costs off) select k, string_agg(s, ',' order by f(v), s) from g group by k;
explain (costs off) select string_agg(s, ',' order by f(v), s) from g;
explain (costs off) select string_agg(s, ',' order by s, f(v)) from g;
set enable_incremental_sort = off;
explain (costs off) select k, string_agg(s, ',' order by f(v), s) from g group by k;
reset enable_incremental_sort;
-- a row that FILTER removes is not sorted, if that could fail
create table z (id int, d int); insert into z values (1, 0), (2, 1), (3, 2);
select array_agg(id order by 10 / d) filter (where d <> 0) from z;
select array_agg(id order by 10 / d, id) filter (where d <> 0) from z group by id > 0;
select array_agg(distinct 10 / d) filter (where d <> 0) from z;
set max_parallel_workers_per_gather = 0;
explain (costs off) select string_agg(s, ',' order by v + 1) filter (where v > 1) from g group by k;
-- the hashed side of a join
set max_parallel_workers_per_gather = 2;
create table h (id int, v int); insert into h select i, 0 from generate_series(1, 12) i;
create table h2 (id int); insert into h2 select i from generate_series(1, 12) i;
update h set v = h.id from h2 where h.id = h2.id and (exists (select from c) or h.id = h.id);
update h set v = v + 1 from h2 where h.id = h2.id and (h.id in (select id from c) or h.id = h.id);
delete from h using h2 where h.id = h2.id and (h.id = any (array(select id from c)) or h.id = h.id) and h.id > 9;
select count(*) from h, h2 where h.id = h2.id and (exists (select from c) or h.id = h.id);
select count(*), sum(v) from h join h2 on h.id = h2.id and r(h.v) + 1 > 0;
