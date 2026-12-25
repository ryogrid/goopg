-- DISTINCT, UNION and the unique inner side of a semi join beyond work_mem.
create function lines(q text) returns setof text language plpgsql as $$
declare l text;
begin
  for l in execute 'explain (analyze, costs off, timing off, summary off, buffers off) ' || q loop
    return next regexp_replace(regexp_replace(l, '(Memory|Disk)( Usage)?: \d+kB', '\1\2: NkB', 'g'), 'Batches: (1\d+|[2-9]\d*)', 'Batches: N');
  end loop;
end $$;
create table t as select g as a, (g * 7919) % 5000 as b, repeat(chr(97 + g % 26), g % 40) as s, (g % 9000)::text::char(12) as c from generate_series(1, 20000) g;
insert into t values (null, null, null, null), (null, null, null, null);
analyze t;
set enable_sort = off;
set max_parallel_workers_per_gather = 0;
select lines('select distinct b % 3 from t');
select lines('select distinct b from t where false');
set work_mem = '64kB';
set enable_hashagg = on;
select lines('select distinct b, s from t');
select lines('select a, s from t union select b, s from t');
select lines('select b, count(*) from t group by b having count(*) > 4');
select count(*), sum(b), sum(length(s)), count(b) from (select distinct b, s from t) x;
select count(*), sum(a), sum(length(s)), count(a) from (select a, s from t union select b, s from t) x;
select count(*), min(c), max(c) from (select distinct c from t) x;
select count(*), min(c), max(c) from (select c from t union select c::char(20) from t union select a::text from t) x;
select * from (select distinct b, s from t) x order by b desc nulls last, s limit 3;
select distinct b, s from t order by b, s limit 3;
select count(*) from t where b in (select a from t where s like 'b%' or a > 100);
select count(*), sum(x.a) from t x where (x.b, x.s) in (select b, s from t where a % 2 = 0);
select count(*) from (select from t union select from t) x;
select count(*) from (select distinct t from t) x;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
begin;
declare c cursor for select distinct a, s from t;
move 5000 in c;
select count(*) > 0 as files from pg_ls_dir('base/pgsql_tmp', true, false);
close c;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
commit;
select sum(1 / (a - 19999)) from (select distinct a, s from t) x;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
