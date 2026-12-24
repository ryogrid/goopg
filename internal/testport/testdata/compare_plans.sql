-- PostgreSQL has operators for these pairs of types, so its plans show no cast.
set timezone='UTC'; set datestyle='ISO,MDY';
create table a(id int primary key, f4 real, f8 float8, d date, t timestamp, z timestamptz);
insert into a select g, g/8.0, g/8.0, date '2020-01-01'+g, timestamp '2020-01-01'+g*interval '1 day', timestamptz '2020-01-01'+g*interval '1 day' from generate_series(1,5000) g;
create table b as select * from a;
create index a_f4 on a(f4); create index a_f8 on a(f8); create index a_d on a(d); create index a_t on a(t); create index a_z on a(z);
create index b_f4 on b(f4); create index b_f8 on b(f8); create index b_d on b(d); create index b_t on b(t); create index b_z on b(z);
create table p1(k real, v int) partition by range(k); create table p1a partition of p1 for values from (0) to (100); create table p1b partition of p1 for values from (100) to (1000);
create table p3(k timestamptz, v int) partition by range(k); create table p3a partition of p3 for values from ('2020-01-01') to ('2025-01-01'); create table p3b partition of p3 for values from ('2025-01-01') to ('2050-01-01');
create table p4(k timestamp, v int) partition by range(k); create table p4a partition of p4 for values from ('2020-01-01') to ('2025-01-01'); create table p4b partition of p4 for values from ('2025-01-01') to ('2050-01-01');
insert into p1 select f4, id from a; insert into p3 select z, id from a; insert into p4 select t, id from a;
analyze;
-- the number of rows comes from the statistics of the column
create function est(q text) returns text language plpgsql as $f$ declare l record; r text := ''; begin
  for l in execute 'explain ' || q loop r := l."QUERY PLAN"; exit; end loop;
  return substring(r from '^(.*?)  ') || substring(r from ' rows=\d+'); end $f$;
select est($$select * from a where f4 < 100::float8$$);
select est($$select * from a where z < '2021-01-01'::timestamp$$);
select est($$select * from a where z < '2021-01-01'::date$$);
select est($$select * from a where d < '2021-01-01'::timestamptz$$);
select est($$select * from a where t < '2021-01-01'::timestamptz$$);
select est($$select * from a where f8 = 7.5::real$$);
-- indexes
explain (costs off) select * from a where f4 = 7.5::float8;
explain (costs off) select * from a where z >= '2021-01-01'::timestamp and z < '2021-01-03'::date;
explain (costs off) select * from a where d = '2021-01-01'::timestamptz;
explain (costs off) select * from a where d < '2020-01-05 12:00'::timestamp;
explain (costs off) select * from a join b on a.f4 = b.f8 where b.f8 < 1;
explain (costs off) select * from a join b on a.z = b.t where b.t < '2020-01-05';
-- merge joins without a sort
set enable_hashjoin = off; set enable_nestloop = off;
explain (costs off) select * from a join b on a.z = b.d;
explain (costs off) select * from a join b on a.z = b.d order by a.z;
reset enable_hashjoin; reset enable_nestloop;
-- partitions
explain (costs off) select * from p1 where k = 7.5::float8;
explain (costs off) select * from p1 where k > 101.5::float8;
explain (costs off) select * from p3 where k < '2021-01-01'::date;
explain (costs off) select * from p4 where k < '2021-01-01'::timestamptz;
prepare q(float8) as select * from p1 where k = $1; set plan_cache_mode=force_generic_plan;
explain (costs off) execute q(7.5); execute q(7.5); execute q(0.1);
select * from p1 where k in (7.5, 0.1);
