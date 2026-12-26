-- A partition is read by its index for a condition on a value of the outer query.
create table p (id int, k int, v text) partition by range (id);
create table p1 partition of p for values from (0) to (5000);
create table p2 partition of p for values from (5000) to (20000);
create table o (id int, k int);
insert into p select g, g % 1000, repeat('x', 40) from generate_series(1, 15000) g;
create index on p (id);
create index on p (k);
insert into o select g * 700, g from generate_series(1, 20) g;
vacuum analyze p, o;
explain (costs off) select o.id, (select max(v) from p where p.id = o.id) from o;
explain (costs off) select o.id, (select count(*) from p where p.k = o.k and p.id < o.id) from o;
explain (costs off) select count(*) from o where o.k = 3 or exists (select from p where p.id = o.id and p.k <> o.k);
select sum(length((select max(v) from p where p.id = o.id))) from o;
select sum((select count(*) from p where p.k = o.k and p.id < o.id)) from o;
select count(*) from o where o.k = 3 or exists (select from p where p.id = o.id and p.k <> o.k);
drop table p, o;
