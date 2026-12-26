-- The junk columns of LockRows: ctid, and tableoid for the members of an Append,
-- or a copy of the row of what is no table.
create table s1(a int, b int);
create table pt(a int, b int, c int) partition by range(a);
create table pt1 partition of pt for values from (0) to (1000);
create table pt2 (c int, b int, a int);
alter table pt attach partition pt2 for values from (1000) to (2000);
create table ih(a int, b int);
create table ih1(z int) inherits (ih);
set enable_hashjoin=off; set enable_nestloop=off; set enable_partitionwise_join=off;
explain (verbose, costs off) select * from pt for update;
explain (verbose, costs off) select a, c from pt order by b limit 3 for update;
explain (verbose, costs off) select * from ih for update;
explain (verbose, costs off) select * from pt, s1 where pt.a=s1.a for update;
explain (verbose, costs off) select * from pt, s1 where pt.a=s1.a for update of s1;
explain (verbose, costs off) select 1 from s1, s1 x where s1.a=x.a for update of x, s1;
explain (verbose, costs off) select 1 from s1, s1 x where s1.a=x.a for update of x for share of s1;
explain (verbose, costs off) select 1 from s1, s1 x where s1.a=x.a for update;
explain (verbose, costs off) select 1 from s1, s1 x where s1.a=x.a for share of x for update of s1, x;
