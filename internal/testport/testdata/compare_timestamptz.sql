-- timestamptz with timestamp and date: the zone of the session decides
set timezone = 'Asia/Tokyo';
select timestamp '2020-01-05 12:00' = timestamptz '2020-01-05 12:00', timestamp '2020-01-05 12:00' < timestamptz '2020-01-05 12:00';
create table t1 (id int, tz timestamptz, ts timestamp, d date);
insert into t1 select i, '2020-01-01 00:00+09'::timestamptz + i*interval '6h', '2020-01-01'::timestamp + i*interval '6h', '2020-01-01'::date + i/4 from generate_series(0, 20) i;
select id from t1 where tz >= date '2020-01-05' order by 1;
select id from t1 where tz < timestamp '2020-01-01 13:00' order by 1;
select count(*) from t1 where tz between d and d + 1;
select tz = ts, ts = tz, d = tz, d = ts, tz::date = d, tz > '2020-01-01' from t1 where id = 4;
-- joins, subqueries, lists
select count(*) from t1 a join t1 b on a.tz = b.ts;
select count(*) from t1 a join t1 b on a.tz = b.d where a.ts <= b.tz;
select count(*) from t1 a join t1 b using (tz) where a.ts = b.tz;
select count(*) from (select ts as x from t1) p join (select tz as x from t1) q using (x);
select count(*) from t1 where tz in (select ts from t1);
select count(*) from t1 where ts not in (select tz from t1 where id > 3);
select count(*) from t1 where ts > all (select tz from t1 where id < 3);
select count(*) from t1 where (id, tz) in (select id, ts from t1);
select count(*) from t1 a where exists (select 1 from t1 b where a.tz = b.d);
select count(*) from t1 where tz = (select d from t1 where id = 4);
select count(*) from t1 where tz in ('2020-01-02'::date, '2020-01-02 06:00'::timestamp);
select count(*) from t1 where ts = any(array['2020-01-02'::timestamptz]);
select count(*) from t1 where tz = any('{2020-01-02}'::date[]);
select count(*) from t1 where (tz, id) >= (d, id);
-- expressions
select case tz when d then 1 when ts then 2 end, nullif(tz, d), nullif(d, tz), greatest(tz, d), tz is distinct from ts from t1 where id < 5 order by id;
select id, tz > lag(ts) over (order by id) from t1 where id < 3;
select max(tz) > max(d) from t1 having max(tz) >= max(ts);
select tz from t1 where id = 0 union select d from t1 where id = 0;
select array[d]::timestamptz[], array[tz]::date[], array[tz]::timestamp[] from t1 where id = 1;
-- partitions, constraints, functions, parameters
create table pt (tz timestamptz) partition by range (tz);
create table pt1 partition of pt for values from ('2020-01-01') to ('2020-01-02');
create table pt2 partition of pt for values from ('2020-01-02') to ('2020-01-03');
insert into pt values ('2020-01-01 05:00'), ('2020-01-02');
select * from pt where tz >= date '2020-01-02';
select * from pt where tz < timestamp '2020-01-02';
create table pl (ts timestamp) partition by list (ts);
create table pl1 partition of pl for values in ('2020-01-01');
create table pl2 partition of pl for values in ('2020-01-02');
insert into pl values ('2020-01-01'), ('2020-01-02');
select * from pl where ts = timestamptz '2020-01-02';
create table ck (tz timestamptz check (tz >= date '2020-01-01'));
insert into ck values ('2020-01-01 00:00');
insert into ck values ('2019-12-31 23:59');
create function f(a timestamptz, b timestamp) returns text language plpgsql as $$ begin return (a = b)::text || (a between b and b)::text; end $$;
select f('2020-01-01', '2020-01-01');
prepare p1(date) as select count(*) from t1 where tz >= $1;
execute p1('2020-01-03');
-- dates that no timestamptz has
select '2202020-10-05'::date > '2020-10-05'::timestamptz, '2202020-10-05'::date = now(), '4714-11-24 BC'::date < '2020-10-05'::timestamptz, 'infinity'::date > now();
select '2202020-10-05'::date::timestamptz;
