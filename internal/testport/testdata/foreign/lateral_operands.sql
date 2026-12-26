-- LATERAL subqueries as operands of joins, and joins in LATERAL subqueries
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L, fdw_startup_cost ''1000'')', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table la(k int, v int); insert into la select i, i%7 from generate_series(1,40) i;
create table lb(k int, w int); insert into lb select i, i%5 from generate_series(1,50,3) i;
create table lc(k int, x int); insert into lc select i, i%3 from generate_series(1,60,2) i;
create foreign table a(k int, v int) server lb options (table_name 'la');
create foreign table b(k int, w int) server lb options (table_name 'lb');
create foreign table c(k int, x int) server lb options (table_name 'lc');
analyze a; analyze b; analyze c;
-- one side of the join is a shard's
create table pa(k int, v int) partition by hash (k); create table pb(k int, w int) partition by hash (k); create table pc(k int, x int) partition by hash (k);
create table la0(k int, v int); create table la1(k int, v int); create table lb0(k int, w int); create table lb1(k int, w int); create table lc0(k int, x int); create table lc1(k int, x int);
create foreign table pa0 partition of pa for values with (modulus 2, remainder 0) server lb options (table_name 'la0');
create foreign table pa1 partition of pa for values with (modulus 2, remainder 1) server lb options (table_name 'la1');
create foreign table pb0 partition of pb for values with (modulus 2, remainder 0) server lb options (table_name 'lb0');
create foreign table pb1 partition of pb for values with (modulus 2, remainder 1) server lb options (table_name 'lb1');
create foreign table pc0 partition of pc for values with (modulus 2, remainder 0) server lb options (table_name 'lc0');
create foreign table pc1 partition of pc for values with (modulus 2, remainder 1) server lb options (table_name 'lc1');
insert into pa select k, v from la; insert into pb select k, w from lb; insert into pc select k, x from lc;
analyze pa; analyze pb; analyze pc;
set enable_partitionwise_join = on;
create function remote_sql(q text) returns setof text language plpgsql as $$ declare l text; begin for l in execute 'explain (verbose, costs off) ' || q loop if l like '%Remote SQL%' then return next trim(l); end if; end loop; end $$;
\set q 'select a.k, s.w from pa a cross join lateral (select b.w from pb b where b.k = a.k) s'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.w from pa a left join lateral (select b.w from pb b where b.k = a.k) s on true'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.* from pa a left join lateral (select b.w from pb b where b.k = a.k and b.w > 1) s on s.w < 4 where a.v = 3'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.* from pa a cross join lateral (select b.w, c.x from pb b left join pc c on b.k = c.k where b.k = a.k) s'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.* from pa a, lateral (select b.w, c.x from pb b left join pc c on b.k = c.k where b.k = a.k) s'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.* from pa a join lateral (select b.k, b.w from pb b where b.k = a.k) s on true left join lateral (select c.x from pc c where c.k = s.k) t on true'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.w from pa a left join lateral (select b.w from pb b where b.k = a.k) s on true where s.w is null'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.w, s.y from a join lateral (select b.w, a.v + b.w as y from b where b.k = a.k) s on s.w = 1'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.w, s.v from a left join lateral (select b.w, a.v from b where b.k = a.k) s on true'
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.w from a left join lateral (select b.w from b join c on b.k = c.k where c.x = a.v) s on true'
select count(*) from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.w from a left join lateral (select b.w from b left join c on b.k = c.k and c.x = a.v where b.k = a.k) s on true'
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, t.x from a left join b on a.k = b.k left join lateral (select c.x, coalesce(b.w, 9) as z from c where c.k = b.w) t on t.z > 1'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.x from a cross join lateral (select t.x from b cross join lateral (select c.x from c where c.k = b.k and c.x < a.v) t where b.k = a.k) s'
select count(*) from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.x from a left join lateral (select t.x from b left join lateral (select c.x from c where c.k = b.k and c.x < a.v) t on true where b.k = a.k) s on true'
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.n from a left join lateral (select count(*) as n from b where b.w = a.v) s on true'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
\set q 'select a.k, s.w from a cross join lateral (select b.w from b where b.k > a.k order by b.w, b.k limit 1) s'
select * from remote_sql(:'q');
select count(*), sum(hashtext(t::text)::int8) from (:q) t;
