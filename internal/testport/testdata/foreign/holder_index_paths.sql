-- A subquery of which an output is a PlaceHolder keeps the index paths and the keys of its tables.
create table a(id int primary key, v int, w text); create table b(id int primary key, v int, w text); create table c(id int primary key, v int, w text);
insert into a select i, i%10, 'w'||i from generate_series(1,1000) i; insert into b select * from a; insert into c select * from a where id<50;
vacuum analyze a;
vacuum analyze b;
vacuum analyze c;
explain (costs off) select q.a, b.id from (select 13 from a where id = 13) q(a) right join b on (q.a = b.id) where b.id between 10 and 15;
explain (costs off) select q.*, b.id from b left join (select 13, id + 1, v from a where v = 3) q(a, b, c) on (q.b = b.id) where b.id between 10 and 15;
explain (costs off) select q.* from b left join (select 13, id, v from a where v = 3) q(a, b, c) on (q.b = b.id);
explain (costs off) select c.id, q.* from c left join (select 13, w || 'x', id from a) q(a, b, c) on (c.id = q.c);
explain (costs off) select c.id, q.* from c left join (select 13, coalesce(w,'x'), id from a) q(a, b, c) on (c.id = q.c);
explain (costs off) select b.id, q.* from b left join (select 13, coalesce(id,3), id from a) q(a, b, c) on (b.id = q.c);
explain (costs off) select b.id, q.a from b left join (select 13, id from a) q(a, c) on (b.id = q.c) where b.id<100;
explain (costs off) select b.id, q.a from b left join (select a.v+a.id is null, a.id from a join c on a.id=c.id) q(a, c) on (b.id = q.c);
explain (costs off) select b.id, q.a from b full join (select 13, id from a) q(a, c) on (b.id = q.c);
explain (costs off) select b.id, q.a from b left join (select 13, id from a) q(a, c) on b.v = q.c where q.a is null;
select b.id, q.* from b left join (select 13, id, v from a where v = 3) q(a, b, c) on (q.b = b.id) where b.id between 1 and 4 order by 1;
select b.id, q.a from b left join (select 13, id from a where id > 2) q(a, c) on b.id = q.c where b.id < 5 order by 1;
-- A child and a constraint that is not valid can have NULL in the column.
create table p(id int not null no inherit, v int); create table p1() inherits (p); alter table p1 alter id drop not null; insert into p values (1, 1); insert into p1 values (null, 2);
select b.id, q.* from b left join (select 13, v from p) q(a, v) on b.id = q.v where b.id < 4 order by 1;
create table n(id int, v int); insert into n values (null, 1), (2, 2); alter table n add constraint nn not null id not valid;
select b.id, q.* from b left join (select 13, v from n) q(a, v) on b.id = q.v where b.id < 4 order by 1;
create table o(k int, d int not null, id int not null); insert into o values (1, 1, 1); alter table o drop d;
select b.id, q.* from b left join (select 13, x from o as o(x, y)) q(a, v) on b.id = q.v where b.id < 3 order by 1;
