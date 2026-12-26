-- partitions on the inner side of a nested loop are read by index-only scans, and the body of EXISTS is planned for its first row
create table s(id int, a int, b int, c int); insert into s select i, i % 50, i % 40, i * 3 from generate_series(1, 200) i;
create table l(id int, b int, c int, pad text) partition by range (id);
create table l1 partition of l for values from (0) to (9000); create table l2 partition of l for values from (9000) to (30000);
insert into l select i, i % 2000, i % 700, repeat('x', 60) from generate_series(1, 20000) i;
create table m(id int, b int, c int, pad text) partition by hash (id);
create table m1 partition of m for values with (modulus 2, remainder 0); create table m2 partition of m for values with (modulus 2, remainder 1);
insert into m select i, i % 2000, i % 700, repeat('y', 60) from generate_series(1, 20000) i;
create table q(id int, b int, c int, pad text); insert into q select i, i % 2000, i % 700, repeat('z', 60) from generate_series(1, 20000) i;
create index on l(id); create index on l(b); create index on m(id); create index on q(id); create index on q(b);
vacuum analyze s; vacuum analyze l; vacuum analyze l1; vacuum analyze l2; vacuum analyze m; vacuum analyze m1; vacuum analyze m2; vacuum analyze q;
explain (costs off) select l.c from m join l on m.id = l.id where l.b = 5;
select count(*), sum(m.id), sum(l.c) from m join l on m.id = l.id where l.b = 5;
-- the column of the outer side is that of the table, too
select max(l.b) from q left join l on q.id = l.b;
select max(l.b), max(l.id) from q right join l on q.id = l.b and q.b = 7;
-- not from the index alone
explain (costs off) select l.c, m.tableoid::regclass from m join l on m.id = l.id where l.b = 5;
select m.tableoid::regclass, count(*) from m join l on m.id = l.id where l.b = 5 group by 1 order by 1;
explain (costs off) select l.c, m from m join l on m.id = l.id where l.b = 5;
select sum(length(m::text)) from m join l on m.id = l.id where l.b = 5;
explain (costs off) select l.c, m.id from m join l on m.id = l.id where l.b = 5 for update;
-- members of UNION ALL
explain (costs off) select l.c, x.id from (select id from q union all select id from l1) x join l on x.id = l.id where l.b = 5;
select count(*), sum(x.id) from (select id from q union all select id from l1) x join l on x.id = l.id where l.b = 5;
select count(*), sum(x.id), min(x.t), max(x.t) from (select id, 1 as t from q union all select id, 2 from l1) x join l on x.id = l.id where l.b = 5;
select count(*), sum(x.i), sum(x.b) from (select id + 1 as i, id, 7 as b from q union all select id, id, b from l1) x join l on x.id = l.id where l.b = 5;
-- the body of EXISTS
explain (costs off) select s.id from s where s.a = 5 or exists (select 1 from q join m on q.id = m.id where q.c < s.c and q.b = s.b);
select count(*) from s where s.a = 5 or exists (select 1 from q join m on q.id = m.id where q.c < s.c and q.b = s.b);
explain (costs off) select s.id from s where s.a = 5 or exists (select 1 from l join m on l.id = m.id where l.c < s.c);
select count(*) from s where s.a = 5 or exists (select 1 from l join m on l.id = m.id where l.c < s.c);
select count(*) from s where s.a = 5 or not exists (select 1 from l join m on l.id = m.id where l.c < s.c and l.b = s.a);
with w as (select * from q) select count(*) from s where s.a = 5 or exists (select 1 from w join m on w.id = m.id where w.c < s.c and w.b = s.b);
