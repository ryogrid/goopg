-- A Merge Append holds the first row of each input until it is used up.
SET client_min_messages = warning;
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN
  FOR i IN 1..3 LOOP
    EXECUTE format('CREATE SERVER s%s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L, async_capable ''true'', fetch_size ''7'')', i, current_setting('port'), current_database());
    EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER s%s OPTIONS (user %L, password_required ''false'')', i, current_user);
  END LOOP;
END $$;
CREATE SCHEMA r;
create table r.a0(k numeric, v text, ts timestamp, c char(3), extra int); create table r.a1(like r.a0); create table r.a2(like r.a0);
create table r.b0(k numeric, q numeric, w varchar(9), extra int); create table r.b1(like r.b0); create table r.b2(like r.b0);
create table a(k numeric, v text, ts timestamp, c char(3), extra int) partition by hash(k); create table b(k numeric, q numeric, w varchar(9), extra int) partition by hash(k);
DO $$ BEGIN
  FOR i IN 0..2 LOOP
    EXECUTE format('CREATE FOREIGN TABLE a%s PARTITION OF a FOR VALUES WITH (modulus 3, remainder %s) SERVER s%s OPTIONS (schema_name ''r'')', i, i, i+1);
    EXECUTE format('CREATE FOREIGN TABLE b%s PARTITION OF b FOR VALUES WITH (modulus 3, remainder %s) SERVER s%s OPTIONS (schema_name ''r'')', i, i, i+1);
  END LOOP;
END $$;
insert into a select g, 'v'||g%9, timestamp '2020-01-01' + g * interval '1 hour', chr(97+g%5), g from generate_series(1,200) g; insert into a select g, repeat('y', g*50), null, null, g+1000 from generate_series(1,40) g; insert into a values (null,null,null,null,-1);
insert into b select g%60, g*1.5, 'w'||g, g from generate_series(1,200) g;
create table p(k int, t text, n numeric, w text) partition by range(k);
create table p1 partition of p for values from (0) to (100); create table p2 partition of p for values from (100) to (200); create table p3 partition of p for values from (200) to (1000);
insert into p select g%300, 't'||g%37, 1e25+g, repeat('z', g%60) from generate_series(1,3000) g;
create index on p(t, k); analyze p; analyze a; analyze b;
set enable_hashagg = off; set enable_partitionwise_aggregate = off; set max_parallel_workers_per_gather = 0;
explain (costs off) select v, count(*), min(ts), sum(k), max(c) from a group by v;
select left(v,5), length(v), count(*), min(ts), sum(k), max(c), max(extra) from a group by v order by v collate "C";
explain (costs off) select k, count(*) from a group by k;
select count(*), sum(c), md5(string_agg(x::text, ',' order by x::text)) from (select k, count(*) c, min(v), max(v), sum(extra) from a group by k) x;
select t, count(*), sum(n), max(w), min(k) from p group by t order by t collate "C" limit 5;
select count(*), md5(string_agg(x::text, ',' order by x::text)) from (select t, k, count(*) c, sum(n), max(w), min(t||w) from p group by t, k) x;
-- grouped by an expression and with columns that depend on the key
select t||'x', max(w), count(*) from p group by 1 order by (t||'x') collate "C" limit 3;
-- whoever keeps the rows has to copy them
select t, array_agg(w||k order by k, w), count(distinct w) from p where k < 12 group by t order by t collate "C" limit 4;
select left(v,3), string_agg(c, '' order by extra) from a where extra < 30 group by v order by v collate "C";
select md5(string_agg(x::text, '')) from (select k, t, w, n from p order by t collate "C", k, n) x;
select k, v, lag(v) over (order by extra), first_value(v) over (order by extra) from a where extra < 8 order by extra;
set enable_hashjoin = off; set enable_nestloop = off;
select count(*), sum(q), md5(string_agg(a.k||coalesce(left(v,9),'-')||w, ',' order by a.extra, b.extra)) from a join b using (k);
select count(*), sum(n), md5(string_agg(x.t||x.w||y.w, ',' order by x.n, y.n)) from p x join p y using (t, k, n);
reset enable_hashjoin; reset enable_nestloop;
-- joins below the merge
set enable_partitionwise_join = on;
select x.t, count(*), max(x.w||y.w), sum(x.n) from p x join p y on x.k = y.k and x.n = y.n group by x.t order by x.t collate "C" limit 4;
begin; declare mc scroll cursor for select extra, left(v,6), k from a order by extra; fetch 3 from mc; fetch absolute 190 from mc; fetch backward 2 from mc; fetch 3 from mc; commit;
select * from (select k, t, n from p order by n limit 3) x union all (select 0, 'c', 1);
select (select max(v) from a where a.k = g) from generate_series(1,3) g;
