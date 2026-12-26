-- a subquery or view below an outer join is part of the join, which goes to the shards
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L, fdw_startup_cost ''1000'')', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table s1a(k int, v int); create table s1b(k int, v int); insert into s1a select i, i%7 from generate_series(1,49) i; insert into s1b select i, i%7 from generate_series(50,99) i;
create table s2a(k int, w int); create table s2b(k int, w int); insert into s2a select i, i%5 from generate_series(1,49,2) i; insert into s2b select i, nullif(i%5,3) from generate_series(50,99,3) i;
create table a(k int, v int) partition by range (k); create table b(k int, w int) partition by range (k);
create foreign table a1 partition of a for values from (0) to (50) server lb options (table_name 's1a');
create foreign table a2 partition of a for values from (50) to (100) server lb options (table_name 's1b');
create foreign table b1 partition of b for values from (0) to (50) server lb options (table_name 's2a');
create foreign table b2 partition of b for values from (50) to (100) server lb options (table_name 's2b');
analyze a; analyze b; analyze a1; analyze a2; analyze b1; analyze b2;
create view va as select k, v from a where v < 5; create view vb as select k, w from b where w > 1;
set enable_partitionwise_join = on;
explain (verbose, costs off) select a.k, a.v, x.w from a left join (select k, w from b) x on a.k = x.k;
explain (verbose, costs off) select a.k, a.v, x.w from a left join (select k, w from b where w > 1) x on a.k = x.k;
explain (verbose, costs off) select a.k, a.v, vb.w from a left join vb on a.k = vb.k;
explain (verbose, costs off) select va.k, va.v, b.w from va left join b on va.k = b.k;
explain (verbose, costs off) select va.k, va.v, vb.w from va left join vb on va.k = vb.k;
explain (verbose, costs off) select vb.k, vb.w, a.v from vb right join a on a.k = vb.k;
explain (verbose, costs off) select va.k, va.v, vb.w from va full join (select k, w from b) vb on va.k = vb.k;
explain (verbose, costs off) select va.k, va.v, vb.w from va left join vb on va.k = vb.k where vb.w = 2;
explain (verbose, costs off) select va.v, count(vb.w) from va left join vb on va.k = vb.k group by va.v;
explain (verbose, costs off) select a.k, x.w, y.v from a left join (select k, w from b) x on a.k = x.k left join va y on y.k = x.k;
explain (verbose, costs off) select a.k, x.w from a left join (select b.k, b.w from b join a on a.k = b.k) x on a.k = x.k;
select a.k, a.v, vb.w from a left join vb on a.k = vb.k order by 1 limit 12;
select count(*), sum(va.k), sum(vb.w) from va left join vb on va.k = vb.k;
select count(*), sum(va.k), sum(vb.w) from va full join (select k, w from b) vb on va.k = vb.k;
select count(*) from va left join vb on va.k = vb.k where vb.k is null;
-- the conditions above reduce the outer joins of a body
explain (verbose, costs off) select * from a left join (select b.k, c.v as x from b left join a c on b.k = c.k) s on a.k = s.x;
explain (verbose, costs off) select * from a left join (select b.k, c.v as x from b left join a c on b.k = c.k) s on a.k = s.k where s.x = 3;
explain (verbose, costs off) select * from a left join (select b.k, c.v as x from b left join a c on b.k = c.k) s on a.k = s.k where s.x is not null;
