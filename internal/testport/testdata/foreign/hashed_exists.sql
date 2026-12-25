-- EXISTS that cannot become a join, over a foreign table: the inner side is fetched once
-- if that is cheaper (AlternativeSubPlan), not once for each outer row.
SET client_min_messages = warning;
SET timezone = 'UTC';
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L, use_remote_estimate ''true'')', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER s OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
CREATE SCHEMA r;
create type tenum as enum ('a', 'b', 'c');
create table r.ft as select g as v, case when g % 50 <> 0 then g % 50 end as k, case when g % 10 <> 0 then (g % 10)::numeric end as k2, 't' || g % 5 as t from generate_series(1, 200) g;
create table r.fy as select g as i4, g / 2.0::float8 as f8, lpad(g::text, 32, '0')::uuid as u, date '2020-01-01' + g as d, timestamptz '2020-01-01 00:00Z' + g * interval '1 h' as ts, g::text::char(8) as c, g::text as v, g * interval '24 h' as iv, g < 0 as b, ('10.0.0.' || g)::inet as ip, 'b'::tenum as e from generate_series(1, 60) g;
analyze r.ft, r.fy;
create foreign table ft (v int, k int, k2 numeric, t text) server s options (schema_name 'r');
create foreign table fy (i4 int, f8 float8, u uuid, d date, ts timestamptz, c char(8), v text, iv interval, b bool, ip inet, e tenum) server s options (schema_name 'r');
create table loc as select * from r.ft; analyze loc;
create table o (k int, k2 numeric, t text, a int);
insert into o select g % 40, g % 7, 't' || g % 11, g from generate_series(1, 300) g;
insert into o values (null, 1, 't1', 1000), (3, null, 't3', 1001), (null, null, null, 1002);
analyze o;
-- several conditions, conditions of its own, a NULL key on both sides
explain (verbose, costs off) select a from o where a = 7 or exists (select 1 from ft where ft.k = o.k);
select count(*), sum(a) from o where a = 7 or exists (select 1 from ft where ft.k = o.k);
explain (verbose, costs off) select a from o where a = 7 or exists (select 1 from ft where ft.k = o.k and o.k2 = ft.k2 and ft.v > 100);
select count(*), sum(a) from o where a = 7 or exists (select 1 from ft where ft.k = o.k and o.k2 = ft.k2 and ft.v > 100);
explain (verbose, costs off) select a from o where a = 7 or not exists (select 1 from ft where ft.k = o.k);
select count(*), sum(a) from o where a = 7 or not exists (select 1 from ft where ft.k = o.k);
select count(*), sum(a) from o where a = 7 or not exists (select 1 from ft where ft.k = o.k and ft.k2 = o.k2);
select count(*), sum(a) from o where not (a = 7 or exists (select 1 from ft where ft.k = o.k and ft.k2 = o.k2));
select count(*), sum(a) from o where (a < 50 or exists (select 1 from ft where ft.k = o.k)) is not false;
-- an empty inner side
select count(*) from o where a = 7 or not exists (select 1 from ft where ft.k = o.k and ft.v < 0);
-- in a target list, expressions on both sides, text
explain (verbose, costs off) select a, exists (select 1 from ft where ft.k = o.k + 1) from o where a < 1000;
select x, count(*), sum(a) from (select a, exists (select 1 from ft where ft.k = o.k + 1) from o) s(a, x) group by 1 order by 1;
select count(*), sum(a) from o where a = 7 or exists (select 1 from ft where ft.t = o.t and ft.v > 60);
select count(*), sum(a) from o where a = 7 or exists (select 1 from ft where ft.k + ft.k = o.k and lower(ft.t) = o.t);
-- a join, and a grouped body
explain (verbose, costs off) select a from o where a = 7 or exists (select 1 from ft join ft f2 on ft.v = f2.v where ft.k = o.k and f2.k2 = 3);
select count(*), sum(a) from o where a = 7 or exists (select 1 from ft join ft f2 on ft.v = f2.v where ft.k = o.k and f2.k2 = 3);
select count(*), sum(a) from o where a = 7 or exists (select ft.k from ft where ft.k = o.k group by ft.k order by 1 limit 5);
-- not hashed: another operator, a condition with both queries in it, a volatile function
explain (verbose, costs off) select a from o where a = 7 or exists (select 1 from ft where ft.k = o.k and ft.v < o.a);
select count(*), sum(a) from o where a = 7 or exists (select 1 from ft where ft.k = o.k and ft.v < o.a);
explain (costs off) select a from o where a = 7 or exists (select 1 from ft where ft.k = o.k and random() < 2);
-- few outer rows
explain (verbose, costs off) select a from o where a = 7 and (k = 100 or exists (select 1 from ft where ft.k = o.k));
-- in UPDATE and DELETE, and an outer side made NULL by a join
begin;
update o set a = -a where a = 7 or exists (select 1 from ft where ft.k = o.k);
select count(*), sum(a) from o where a < 0;
delete from o where a = 9 or not exists (select 1 from ft where ft.k = o.k);
select count(*), sum(a) from o;
rollback;
select count(*), count(x.k) from o left join (select * from o where a < 20) x on x.a = o.a
  where o.a = 150 or not exists (select 1 from ft where ft.k = x.k);
-- the same over a local table
explain (costs off) select a from o where a = 7 or exists (select 1 from loc where loc.k = o.k and loc.k2 = o.k2);
select count(*), sum(a) from o where a = 7 or exists (select 1 from loc where loc.k = o.k and loc.k2 = o.k2);
explain (costs off) select a from o where a = 7 or not exists (select 1 from loc where loc.k = o.k);
select count(*), sum(a) from o where a = 7 or not exists (select 1 from loc where loc.k = o.k);
-- each type of a key
create table ty (i8 bigint, f8 float8, u uuid, d date, ts timestamptz, c char(5), v varchar(9), iv interval, b bool, ip inet, e tenum);
insert into ty select g, g / 4.0, lpad(g::text, 32, '0')::uuid, date '2020-01-01' + g, timestamptz '2020-01-01 00:00Z' + g * interval '1 h', g::text, g::text, g * interval '1 day', g % 2 = 0, ('10.0.0.' || g)::inet, (array['a', 'b', 'c'])[1 + g % 3]::tenum from generate_series(1, 200) g;
analyze ty;
select count(*) filter (where i8), count(*) filter (where f8), count(*) filter (where u), count(*) filter (where d), count(*) filter (where ts), count(*) filter (where c),
  count(*) filter (where v), count(*) filter (where iv), count(*) filter (where b), count(*) filter (where ip), count(*) filter (where e)
from (select exists (select from fy where fy.i4 = ty.i8), exists (select from fy where fy.f8 = ty.f8), exists (select from fy where fy.u = ty.u), exists (select from fy where fy.d = ty.d),
  exists (select from fy where fy.ts = ty.ts), exists (select from fy where fy.c = ty.c), exists (select from fy where fy.v = ty.v), exists (select from fy where fy.iv = ty.iv),
  exists (select from fy where fy.b = ty.b), exists (select from fy where fy.ip = ty.ip), exists (select from fy where fy.e = ty.e) from ty) s(i8, f8, u, d, ts, c, v, iv, b, ip, e);
-- a large inner side with an index: read once for many rows, asked for few
create table big as select g as k, g % 10 as v from generate_series(1, 50000) g; create index on big (k); analyze big;
explain (costs off) select a from o where a = 7 and (k = 100 or exists (select 1 from big where big.k = o.k and v < 100));
explain (costs off) select a from o where a = 7 and (k = 100 or exists (select 1 from big where big.k = o.k and v < 100)) and k < (select max(v) from loc);
explain (costs off) select x.k from big x where x.v = 3 or not exists (select 1 from big where big.k = x.k);
select count(*) from big x where x.v = 3 or not exists (select 1 from big where big.k = x.k + 5);
