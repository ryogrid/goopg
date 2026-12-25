-- an outer join under IS NULL is an anti join, done by the partitions; the columns of its nullable side are NULL
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table a1(k int, v int); create table a2(k int, v int); create table b1(k int, w int); create table b2(k int, w int);
insert into a1 select i%100, i from generate_series(1,1000) i; insert into a2 select 100+i%100, i from generate_series(1,1000) i;
insert into b1 select i%100, i from generate_series(1,80) i; insert into b2 select 100+i%100, i from generate_series(1,80) i;
create table pa(k int, v int) partition by range (k); create table pb(k int, w int) partition by range (k);
create foreign table pa1 partition of pa for values from (0) to (100) server lb options (table_name 'a1');
create foreign table pa2 partition of pa for values from (100) to (200) server lb options (table_name 'a2');
create foreign table pb1 partition of pb for values from (0) to (100) server lb options (table_name 'b1');
create foreign table pb2 partition of pb for values from (100) to (200) server lb options (table_name 'b2');
analyze pa; analyze pb; analyze pa1; analyze pa2; analyze pb1; analyze pb2;
create view vb as select k, w from pb where w > 5;
set enable_partitionwise_join=on; set enable_partitionwise_aggregate=on;
explain (verbose, costs off) select pa.k, pa.v, pb.w from pa left join pb on pa.k = pb.k and pb.w > 70 where pb.k is null and pa.v < 5;
select pa.k, pa.v, pb.w from pa left join pb on pa.k = pb.k and pb.w > 70 where pb.k is null and pa.v < 5 order by 1, 2;
explain (verbose, costs off) select pb.w, pa.k from pb right join pa on pa.k = pb.k where pb.k is null;
explain (verbose, costs off) select pb.w, pa.k from pb full join pa on pa.k = pb.k where pb.k is null and pa.v < 100;
explain (verbose, costs off) select pa.k, count(*), count(vb.w) from pa left join vb on pa.k = vb.k where vb.k is null and pa.v < 100 group by pa.k;
select sum(k), count(*), sum(c), sum(n) from (select pa.k, count(*) as c, count(vb.w) as n from pa left join vb on pa.k = vb.k where vb.k is null and pa.v < 100 group by pa.k) x;
explain (verbose, costs off) select pa.k, pa.v, vb.w, x.w from pa left join vb on pa.k = vb.k left join pb x on x.k = pa.k where vb.k is null and pa.v < 100;
select pa.k, pa.v, vb.w, x.w from pa left join vb on pa.k = vb.k left join pb x on x.k = pa.k where vb.k is null and pa.v < 6 order by 1, 2;
-- inside a view or subquery, and by a condition above it
explain (verbose, costs off) select s.k, s.w, x.v from (select pa.k, pb.w from pa left join pb on pa.k = pb.k where pb.k is null) s left join pa x on x.k = s.k where s.k < 50;
explain (verbose, costs off) select s.k, s.w from (select pa.k, pb.w, pb.k as bk from pa left join pb on pa.k = pb.k) s where s.bk is null;
explain (verbose, costs off) select x.v, s.w from pa x join (select pa.k, pb.w, pb.k as bk from pa left join pb on pa.k = pb.k) s on x.k = s.k where s.bk is null;
explain (verbose, costs off) select x.v, s.w from pa x left join (select pa.k, pb.w, pb.k as bk from pa join pb on pa.k = pb.k) s on x.k = s.bk where s.bk is null;
select count(*), sum(x.v), count(s.w) from pa x left join (select pa.k, pb.w, pb.k as bk from pa join pb on pa.k = pb.k) s on x.k = s.bk where s.bk is null;
