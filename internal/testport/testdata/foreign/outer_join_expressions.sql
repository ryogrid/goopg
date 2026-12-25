-- expressions as outputs of subqueries and views in outer joins: nobody reads them, they are strict, or no outer join can make them NULL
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
create view vb as select k, w, w > 2 as big, coalesce(w, 0) as w0 from pb;
\set q 'select a.k, s.w from pa a left join vb s on a.k = s.k where a.v < 3'
explain (verbose, costs off) :q;
:q order by 1, 2;
\set q 'select s.w0, a.k from vb s left join pa a on a.k = s.k'
explain (verbose, costs off) :q;
:q order by 1, 2;
\set q 'select a.k, s.big from pa a left join vb s on a.k = s.k where a.v < 3'
explain (verbose, costs off) :q;
:q order by 1, 2;
\set q 'select a.k, s.k1, s.d from pa a left join (select k, k + 1 as k1, w * 2 as d, 5 as five from pb) s on a.k = s.k and s.d > 2'
explain (verbose, costs off) :q;
:q order by 1, 2;
\set q 'select a.k, s.p from a left join (select b.k, b.w + c.x as p from b join c on b.k = c.k) s on a.k = s.k'
explain (verbose, costs off) :q;
:q order by 1, 2;
\set q 'select a.k, s.w0 from (select k, coalesce(w, 0) as w0 from b) s left join a on a.k = s.k and s.w0 = 1'
explain (verbose, costs off) :q;
:q order by 1, 2;
\set q 'select a.k, s.one from pa a left join (select k, 1 as one from pb) s on a.k = s.k where a.k < 9'
explain (costs off) :q;
:q order by 1, 2;
\set q 'select a.k, s.w0, c.x from pa a left join vb s on a.k = s.k left join pc c on c.k = s.k and c.x = s.w0 where a.k < 9'
explain (costs off) :q;
:q order by 1, 2;
\set q 'select a.k from pa a left join vb s on a.k = s.k where s.w0 is null and a.k < 9'
explain (costs off) :q;
:q order by 1;
\set q 'select a.k from a left join (select k, coalesce(w, 0) as w0 from b) s on a.k = s.k where s.w0 > 3'
explain (costs off) :q;
:q order by 1;
\set q 'select a.k, s.w0 from a left join (select b.k, coalesce(b.w, c.x) as w0 from b join c on b.k = c.k) s on a.k = s.k where a.k < 9'
explain (costs off) :q;
:q order by 1, 2;
\set q 'select a.k, s.w0 from pa a left join (select b.k, coalesce(b.w, c.x) as w0 from pb b join pc c on b.k = c.k) s on a.k = s.k where a.k < 9'
explain (costs off) :q;
:q order by 1, 2;
\set q 'select a.k, s.one, s.w from a full join (select 1 as one, w from b) s on a.k = s.one and a.v = s.w where a.k < 3 or a.k is null'
explain (costs off) :q;
:q order by 1, 2, 3;
\set q 'select s.w0, count(*) from pa left join (select k, coalesce(w, 0) as w0 from pb) s on pa.k = s.k group by s.w0'
explain (costs off) :q;
:q order by 1, 2;
-- what is sent
set enable_partitionwise_aggregate = on;
create function remote_sql(q text) returns setof text language plpgsql as $$ declare l text; begin for l in execute 'explain (verbose, costs off) ' || q loop if l like '%Remote SQL%' then return next trim(l); end if; end loop; end $$;
select * from remote_sql('select a.k, s.w, s.one from pa a left join (select k, w, 1 as one from pb) s on a.k = s.k');
select * from remote_sql('select a.k, s.w, s.big, s.w0 from pa a left join vb s on a.k = s.k where a.v < 3');
select * from remote_sql('select a.k, s.w from pa a left join vb s on a.k = s.k where a.v < 3');
select * from remote_sql('select a.k, s.w0, c.x from pa a left join vb s on a.k = s.k left join pc c on c.k = s.k and c.x = s.w0');
select * from remote_sql('select a.k from pa a left join vb s on a.k = s.k where s.w0 is null');
select * from remote_sql('select a.k, sum(s.w0) from pa a left join vb s on a.k = s.k group by a.k');
select * from remote_sql('select a.k, s.w0 from a left join (select k, coalesce(w,0) w0 from b) s on a.k = s.k');
select * from remote_sql('select s.w0, a.k from vb s left join pa a on a.k = s.k');
select * from remote_sql('select a.k, s.w0 from a left join (select b.k, coalesce(b.w,c.x) w0 from b join c on b.k = c.k) s on a.k = s.k');
-- the condition of a full join reads an output that is not strict: such a join is not sent
select t.w, count(*) from (select (i.k is null)::int as n from (select * from a where k = v) i left join c on c.k = i.k) s full join ((select k, w from b where exists (select 1 from c where c.k = b.k)) t left join c c2 on t.k = c2.k) on c2.k = s.n group by 1 order by 1;
