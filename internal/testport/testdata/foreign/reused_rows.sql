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
insert into a select g, case when g%3 = 0 then null else 'v'||g end, timestamp '2020-01-01' + g * interval '1 hour', chr(97+g%5), g from generate_series(1,120) g;
insert into a values ('NaN','nan','infinity','n',0), (null,'null',null,null,-1), (7.00,'seven',null,'x',1007);
insert into b select g%60 + case when g%2=0 then 0.0 else 0.00 end, case when g%7 = 0 then null when g%11 = 0 then 'NaN' else g*1.50 end, 'w'||g, g from generate_series(1,200) g;
insert into b values ('NaN',1,'nan',0), (null,2,'null',-1);
analyze a; analyze b; analyze a0; analyze a1; analyze a2; analyze b0; analyze b1; analyze b2;
\set q1 'select count(*), sum(b.q) filter (where b.q <> \'NaN\'), md5(string_agg(a::text||b::text, \',\' order by a.extra, b.extra)) from a join b on a.k = b.k'
\set q2 'select a.k, a.v, a.ts, sum(b.q), count(b.w), max(b.w) from a left join b on a.k = b.k group by a.k, a.v, a.ts order by a.k, a.v limit 12'
\set q3 'select md5(string_agg(x::text, \',\' order by x.extra)) from (select distinct on (c) * from a order by c, extra) x'
\set q4 'select count(*), md5(string_agg(coalesce(a::text,\'-\')||coalesce(b::text,\'-\'), \',\' order by a.extra, b.extra)) from a full join (select * from b where extra%2 = 0) b on a.k = b.k'
\set q5 'select md5(string_agg(v||l::text, \',\' order by extra)) from (select a.v, a.extra, lag(a) over (order by a.extra) l from a) x'
\set q6 'with m as materialized (select * from b) select count(*), md5(string_agg(m::text, \',\' order by extra)) from m'
\set q7 'select count(*), min(k), max(k), min(ts), max(v), max(c) from a where exists (select 1 from b where b.k = a.k and b.q > 3)'
\set q8 'select c, array_agg(v order by extra) from a where extra < 20 group by c order by c'
\set q9 'select k, extra from a where k in (select k from b where w like \'w1_\') order by k, extra limit 9'
\set q10 'select count(*), md5(string_agg(a0::text||b0::text, \',\' order by a0.extra, b0.extra)) from a0 left join b0 on a0.k = b0.k'
\set q11 'select count(*), sum(x) from (select k x from a union all select q from b where q <> \'NaN\') u where x <> \'NaN\''
\set q12 'select * from (select a.*, row_number() over (partition by c order by extra desc) n from a) x where n = 1 order by c'
\set all ':q1; :q2; :q3; :q4; :q5; :q6; :q7; :q8; :q9; :q10; :q11; :q12;'
:all
set enable_partitionwise_join = on; set enable_partitionwise_aggregate = on;
:all
set enable_hashjoin = off; set enable_hashagg = off;
:all
set enable_mergejoin = off;
:all
set enable_material = off; set enable_nestloop = on; set enable_memoize = off;
:all
reset all;
begin; declare cu scroll cursor for select a.k, a.v, b.w from a0 a join b1 b on b.extra = a.extra order by a.extra; fetch 3 from cu; fetch backward 2 from cu; fetch absolute 5 from cu; commit;
begin; update a set v = b.w from b where a.extra = b.extra and b.extra < 9; delete from a using b where a.k = b.k and b.extra between 50 and 55; :q1; select * from a where extra < 9 order by extra; rollback;
