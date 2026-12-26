-- EXISTS and IN in subqueries below outer joins, and in ON clauses: the join goes to the server, also that of partitions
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
\set q 'select a.k, s.w from a left join (select k, w from b where exists (select from c where c.k = b.k and c.x = 1)) s on a.k = s.k where a.v < 3'
explain (verbose, costs off) :q;
:q order by 1;
\set q 'select a.k, b.w from a left join b on a.k = b.k and b.k in (select k from c where x > 0) where a.v < 3'
explain (verbose, costs off) :q;
:q order by 1;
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
\set q 'select r.k, s.w from (select k, v from pa where v < 3) r left join (select k, w from pb where exists (select from pc where pc.k = pb.k and pc.x = 1)) s on r.k = s.k'
explain (verbose, costs off) :q;
:q order by 1;
\set q 'select r.k, s.w from (select k, v from pa where v < 3) r left join (select k, w from pb where not exists (select from pc where pc.k = pb.k and pc.x = 1)) s on r.k = s.k'
explain (verbose, costs off) :q;
:q order by 1;
