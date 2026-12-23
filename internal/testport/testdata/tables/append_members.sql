-- The members of an Append: every one is planned like a table, in its own columns.
\pset footer off
set client_min_messages=error;
set max_parallel_workers_per_gather=0;
create table p(a int, b int, c text);
create table c1(d int) inherits (p);
create table c2(x int, c text, b int, a int);
alter table c2 inherit p;
insert into p select i, i%10, 'p'||i from generate_series(1,2000) i;
insert into c1 select i, i%10, 'c'||i, i from generate_series(1,3000) i;
insert into c2 select i, 'd'||i, i%10, i from generate_series(1,4000) i;
create index on p(a);
create index on c1(a);
create index on c2(a);
create index on c2(b,a);
create table pt(a int, b int, c text) partition by hash (a);
create table pt1 partition of pt for values with (modulus 2, remainder 0);
create table pt2 (c text, b int, a int);
alter table pt attach partition pt2 for values with (modulus 2, remainder 1);
insert into pt select i, i%10, 'p'||i from generate_series(1,6000) i;
create index on pt(a);
analyze;
-- every member has an index in the order
explain (costs off) select * from p order by a;
explain (costs off) select * from p order by a limit 5;
select * from p order by a, c limit 5;
explain (costs off) select a,c from p where b = 3 order by a limit 5;
select a,c from p where b = 3 order by a, c limit 5;
-- a partition with its columns in another order
explain (costs off) select * from pt order by a limit 5;
select * from pt order by a limit 5;
-- members of UNION ALL that are parents themselves
explain (costs off) select a, b from p union all select a, b from c2 order by a limit 5;
select a, b from p union all select a, b from c2 order by a, b limit 5;
explain (costs off) select * from (select 1 t, a from pt union all select 2, x from c2) s order by t, a limit 5;
select * from (select 1 t, a from pt union all select 2, x from c2) s order by t, a limit 5;
explain (costs off) select * from (select 1 t, a from c1 union all select 2, x from c2) s order by t;
explain (costs off) select a, count(*) from p group by a;
explain (costs off) select max(a), min(a) from p;
select max(a), min(a) from p;
explain (costs off) select * from (select * from pt union all select * from pt1) s where a = 5;
select * from (select * from pt union all select * from pt1) s where a = 5;
-- backwards
explain (costs off) select * from p order by a desc limit 5;
select * from p order by a desc, c limit 5;
explain (costs off) select * from (select a+1 as z from p union all select x from c2) s order by z limit 3;
select * from (select a+1 as z from p union all select x from c2) s order by z limit 3;
-- an index with a value of the outer row, and one member without an index
create table o(k int); insert into o values (5),(7); analyze o;
explain (costs off) select * from o join (select a, c from p union all select x, c from c2) s on s.a = o.k;
select * from o join (select a, c from p union all select x, c from c2) s on s.a = o.k order by 1,2,3;
select * from o join p on p.a = o.k order by k, c;
select * from (select a, b from p union all select x, b from c2) s order by a, b limit 5;
select * from (select a from p union all select a from pt) s order by a limit 4;
-- a sort below the append keeps the place of the row
create table r(a int, b int) partition by range(a); create table r1 partition of r for values from (0) to (1000);
create table r2 partition of r for values from (1000) to (2000); create table r3(b int, a int); alter table r attach partition r3 for values from (2000) to (3000);
insert into r select i, i from generate_series(0,2999) i; create index on r1(a); analyze r;
explain (costs off) select ctid, a from r where a < 2500 order by a limit 2;
select ctid, tableoid::regclass, a from r where a in (5, 1500, 2500) order by a;
create table h(a int, b int); create table h1() inherits (h); insert into h select i,i from generate_series(1,2000) i; insert into h1 select i,i from generate_series(1,2000) i; create index on h(a); analyze h, h1;
select ctid, tableoid::regclass, a from h where a < 3 order by a, tableoid::regclass::text;
