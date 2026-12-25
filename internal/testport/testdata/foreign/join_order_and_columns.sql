-- the order and the columns of foreign scans below joins done here
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L, fdw_startup_cost ''1000'')', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table l1(k int, v int, w int); create table l2(k int, v int, w int);
insert into l1 values (4,1,1),(2,1,1),(1,null,2),(3,3,3),(2,2,0),(null,1,2),(4,4,1),(0,2,1),(3,0,4);
insert into l2 values (1,1,1),(2,1,3),(4,4,2),(3,null,1),(0,2,1);
create foreign table f1(k int, v int, w int) server lb options (table_name 'l1');
create foreign table f2(k int, v int, w int) server lb options (table_name 'l2');
create table s1 as select * from l1 where k in (0,1); create table s2 as select * from l1 where k not in (0,1) or k is null;
create table p(k int, v int, w int) partition by list (k);
create foreign table p1 partition of p for values in (0,1) server lb options (table_name 's1');
create foreign table p2 partition of p default server lb options (table_name 's2');
analyze l1; analyze l2; analyze f1; analyze f2; analyze p;
-- the order of a foreign join is kept
select x1.k from f1 x1 left join f1 x2 on x1.k = x2.k left join f2 x3 on coalesce(x2.v, 1) = x3.w order by 1;
explain (verbose, costs off) select x1.k from f1 x1 left join f1 x2 on x1.k = x2.k left join f2 x3 on coalesce(x2.v, 1) = x3.w order by 1;
select x1.k, count(*), count(x3.w) from f1 x1 full join f1 x2 on x1.k = x2.k left join f2 x3 on x2.v = x3.v and coalesce(x2.v, 1) = x3.w group by 1;
explain (verbose, costs off) select x1.k, count(*), count(x3.w) from f1 x1 full join f1 x2 on x1.k = x2.k left join f2 x3 on x2.v = x3.v and coalesce(x2.v, 1) = x3.w group by 1;
select x1.k from f1 x1 left join f1 x2 on x1.k = x2.k left join (select w from f2 where v > 0) x3 on coalesce(x2.v, 1) = x3.w order by 1 desc;
-- a column that only a condition of an equivalence class reads
select x.w, y.v from f1 x, l2 y where x.k = x.v and x.k = y.k order by 1, 2;
select x.w, y.v from l2 y, (select * from f1 where k = v) x where x.k = y.k order by 1, 2;
select x.w, y.v from p x, l2 y where x.k = x.v and x.k = y.k order by 1, 2;
select x.w, y.v from p x, p y where x.k = x.v and x.k = y.k order by 1, 2;
set enable_partitionwise_join = on;
select x.w, y.v from p x, p y where x.k = x.v and x.k = y.k order by 1, 2;
reset enable_partitionwise_join;
select x.w, y.v from p x left join l2 y on x.k = y.k where x.k = x.v order by 1, 2;
select x.w from p x where x.k = x.v and exists (select from l2 y where x.k = y.k) order by 1;
select x.w, y.v, z.w from f1 x, l2 y, p z where x.k = x.v and x.k = y.k and z.v = y.k and z.v = z.w order by 1, 2, 3;
