-- A foreign scan returns each row in the memory of the one before if the plan
-- above allows it. Whoever keeps rows has to keep the right ones.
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
insert into a select g, 'v'||g, timestamp '2020-01-01' + g * interval '1 hour', chr(97+g%5), g from generate_series(1,60) g; insert into a values (null,null,null,null,-1);
insert into b select g%60, g*1.5, 'w'||g, g from generate_series(1,200) g;
insert into a select 1000+n, repeat(chr(96+n), s), null, 'z', 1000+n from (values (1,1019),(2,1020),(3,4091),(4,8190),(5,65530),(6,65536),(7,200000),(8,3),(9,1100000),(10,0),(11,1),(12,300000)) v(n,s);
create table l(id int, k numeric, t text); insert into l select g, g%7+1, 'l'||g from generate_series(1,70) g; analyze l; analyze a; analyze b; analyze a0; analyze b0;
\set long 'select count(*), sum(length(v)), md5(string_agg(extra||md5(coalesce(v,\'-\')), \',\' order by extra)) from a'
:long;
alter server s1 options (set fetch_size '1'); alter server s2 options (set fetch_size '1000'); :long;
begin; declare lc scroll cursor for select extra, length(v), md5(v) from a where extra > 1000 order by extra; fetch all from lc; fetch backward 4 from lc; fetch absolute 9 from lc; commit;
begin; declare nc cursor for select v, extra from a0 where extra between 1 and 30 order by extra; fetch 2 from nc; select count(*) from b0; fetch 3 from nc; commit;
-- parameterized rescans, memoize, material
set enable_hashjoin = off; set enable_mergejoin = off;
\set lat 'select l.id, l.t, x.* from l, lateral (select k, v, extra from a where a.k = l.k and a.extra < 100 offset 0) x where l.id < 12 order by l.id, x.extra'
\set lat2 'select count(*), md5(string_agg(l.id||x::text, \',\' order by l.id, x.extra)) from l, lateral (select a.k, a.v, a.extra, b.q, b.extra bx from a join b on a.k = b.k where a.k = l.k order by b.extra limit 2) x'
\set lat3 'select count(*), md5(string_agg(l.id||a.v||coalesce(b.w,\'-\'), \',\' order by l.id, a.extra, b.extra)) from l join a on a.k = l.k left join b on b.k = a.k and b.extra > l.id where a.extra < 100'
\set lat4 'select l.id, (select v from a where a.k = l.k and a.extra < 100), (select array_agg(w order by extra) from b where b.k = l.k), exists (select 1 from b where b.k = l.k and b.extra > 100+l.id*2) from l where id <= 16 order by id'
\set all ':lat; :lat2; :lat3; :lat4;'
:all
set enable_memoize = off; :all
set enable_material = off; :all
reset all; :all
-- windows and aggregates that keep their input
select extra, v, first_value(v) over w, last_value(w2) over w, nth_value(v,3) over w from (select a.extra, a.v, b.w w2 from a join b on a.k = b.k where a.extra < 6) x window w as (partition by extra%2 order by extra, w2 rows between 1 preceding and 1 following) order by extra, w2;
select extra%3, array_agg(v order by extra desc), array_agg(a order by a.extra) filter (where extra < 7), min(v), max(ts), (array_agg(distinct c))[1:3], percentile_disc(0.5) within group (order by v) from a where extra between 1 and 20 group by 1 order by 1;
select md5(string_agg(x::text, ',' order by x::text)) from (select distinct v, c from a where extra < 100 union select w, 'q' from b intersect select w, 'q' from b0 except select 'w3', 'q') x;
with recursive r as (select k, v, 1 n from a where extra = 1 union all select a.k, r.v||a.v, n+1 from r join a on a.k = r.k+1 where n < 6 and a.extra < 100) select * from r order by n;
select md5(string_agg(coalesce(a::text,'-')||coalesce(b::text,'-'), ',' order by a.extra, b.extra)) from a0 a full join b1 b on a.extra = b.extra;
do $$ declare r record; q text := ''; begin for r in select a.v, b.w from a join b on a.k = b.k where a.extra < 9 order by a.extra, b.extra loop q := q || r.v || r.w; end loop; raise notice '%', md5(q); end $$;
insert into l select extra, k, v from a where extra between 100 and 2000; select id, length(t) from l where id > 100 order by id;
create table cp as select * from a; select count(*), sum(length(v)), count(distinct v) from cp;
begin; update a0 set v = v||'!' where extra < 20; update a set v = v||l.t from l where a.k = l.k and l.id < 8 and a.extra < 100; :lat; with d as (delete from b using a where a.k = b.k and a.extra < 4 returning b.extra, a.v) select * from d order by extra, v; rollback;
