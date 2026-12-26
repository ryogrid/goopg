-- The counts of EXPLAIN (ANALYZE, BUFFERS): each node has the blocks of its own calls,
-- and the index scans their searches.
set max_parallel_workers_per_gather = 0;
create table eu (a int primary key, b int, c text);
insert into eu select x, x % 500, repeat('c', 200) from generate_series(1, 20000) x;
create index eu_b on eu (b);
create table eo (k int primary key, r int);
insert into eo select x, x % 1000 from generate_series(1, 20000) x;
create index eo_r on eo (r);
vacuum analyze eu;
vacuum analyze eo;
create function usage(q text) returns setof text language plpgsql as $$
declare l text; n int;
begin
  for l in execute 'explain (analyze, buffers, costs off, timing off, summary off) ' || q loop
    exit when l = 'Planning:';
    if l ~ 'Buffers: ' then
      -- how many shared blocks, roughly, and whether there are temporary ones
      select sum(m[1]::int) into n from regexp_matches(split_part(l, 'temp', 1), '(?:hit|read)=(\d+)', 'g') m;
      l := substring(l from '^ *') || 'Buffers: '
        || case when n is null then '' when n < 50 then 'few' when n < 400 then 'some' else 'many' end
        || case when l ~ 'temp read=\d+ written=\d+' then ' temp read written' when l ~ 'temp written' then ' temp written' else '' end;
    end if;
    return next regexp_replace(l, '(Memory Usage|Disk|Memory|Buckets|Batches): [0-9]+', '\1: N', 'g');
  end loop;
end $$;
select usage('select count(c) from eu');
select usage('select a from eu where a > 10 and b = 7');
-- The outer side is not charged with what the inner one reads.
set enable_hashjoin = off; set enable_mergejoin = off; set enable_seqscan = off; set enable_memoize = off;
set enable_indexscan = off;
select usage('select count(eu.c) from eo, eu where eo.r < 10 and eu.a = eo.k and eu.c > ''a''');
reset all;
set max_parallel_workers_per_gather = 0;
-- The Hash and the scan below it, with and without a filter.
set enable_mergejoin = off; set enable_nestloop = off; set enable_indexonlyscan = off;
select usage('select count(*) from eo join eu on a = k where b < 400');
set work_mem = '64kB';
select usage('select count(c) from eo join eu on a = k');
select usage('select c, a from eu order by c, a');
reset work_mem;
-- The subquery in the select list belongs to the scan.
select usage('select k, (select count(*) from eu where b = eo.r) from eo where k < 400');
-- Never executed.
select usage('select * from eo where k = 5 and exists (select from eu where a = -1)');
-- One search for the values of an array that are on one page.
set enable_bitmapscan = off;
select usage('select k from eo where k in (1, 2, 3, 50, 9000, 9001, 25000)');
select usage('select c from eu where a in (1, 2, 3, 50, 9000, 9001, 25000) and b > 0');
set enable_indexonlyscan = on;
select usage('select k from eo where k in (1, 2, 3, 50, 9000, 9001, 25000)');
set enable_bitmapscan = on; set enable_indexscan = off; set enable_indexonlyscan = off; set enable_seqscan = off;
select usage('select k from eo where k in (1, 2, 3, 50, 9000, 9001, 25000)');
select k from eo where k in (1, 2, 3, 50, 9000, 9001, 25000) order by k;
create temp table et (x int);
explain (verbose, costs off) select x from et;
explain (verbose, costs off, format json) select x from et;
