-- The WHERE clause and the comparison of IN reduce the outer joins in the body of a
-- sublink before it becomes a semi or anti join.
create table sja (i int, j int);
create table sjb (i int, j int, k int);
create table sjc (i int, j int);
insert into sja select nullif(g % 20, 3), g % 7 from generate_series(1, 60) g;
insert into sjb select g % 25, nullif(g % 6, 2), g from generate_series(1, 80) g;
insert into sjc select nullif(g % 30, 4), nullif(g % 5, 1) from generate_series(1, 50) g;
analyze sja, sjb, sjc;
explain (costs off) select * from sja a where a.i in (select c.j from sjb b left join sjc c on b.i = c.i where b.j = a.j);
explain (costs off) select * from sja a where exists (select from sjb b left join sjc c on b.i = c.i where c.j = a.j and b.k > 3);
explain (costs off) select * from sja a where not exists (select from sjb b full join sjc c on b.i = c.i where c.j = a.j and b.k = a.i);
select count(*), sum(i) from sja a where a.i in (select c.j from sjb b left join sjc c on b.i = c.i where c.i = a.j);
select count(*), sum(i) from sja a where a.i in (select c.j from sjb b left join sjc c on b.i = c.i where b.j = a.j);
select count(*), sum(i) from sja a where a.i in (select coalesce(c.j, 1) from sjb b left join sjc c on b.i = c.i where b.j = a.j);
select count(*), sum(i) from sja a where a.i in (select b.j from sjb b left join sjc c on b.i = c.i where c.i is null and b.j = a.j);
select count(*), sum(i) from sja a where a.i <> all (select c.j from sjb b left join sjc c on b.i = c.i where b.j = a.j);
select count(*), sum(i) from sja a where a.i not in (select c.j from sjb b left join sjc c on b.i = c.i where b.j = a.j);
select count(*), sum(i) from sja a where a.i <> any (select c.j from sjb b left join sjc c on b.i = c.i where b.j = a.j);
select count(*), sum(i) from sja a where exists (select from sjb b left join sjc c on b.i = c.i where c.j = a.j and b.k > 3);
select count(*), sum(i) from sja a where not exists (select from sjb b full join sjc c on b.i = c.i where c.j = a.j and b.k = a.i);
select count(*), sum(i) from sja a where not exists (select from sjb b right join sjc c on b.i = c.i where c.j = a.j and b.k is null);
select count(*), sum(i) from sja a where (a.i, a.j) in (select b.j, c.j from sjb b full join sjc c on b.i = c.i where c.i < 20 or b.k = a.i);
-- What is left of an outer join is one input of the semi join, planned once.
explain (costs off) select * from sja a where a.i in (select coalesce(c.j, b.k) from sjb b full join sjc c on b.i = c.i where coalesce(b.j, c.i) = a.j);
select count(*), sum(i) from sja a where a.i in (select b.i from sjb b left join sjc c on b.i = c.i where b.j = a.j and c.j is null);
select count(*), sum(i) from sja a where a.i in (select coalesce(c.j, b.k) from sjb b full join sjc c on b.i = c.i where coalesce(b.j, c.i) = a.j);
select count(*), sum(i) from sja a where (a.i, 1) in (select coalesce(c.j, b.k), 1 from sjb b full join sjc c on b.i = c.i where coalesce(b.j, c.i) > a.j);
select count(*), sum(i) from sja a where a.i > any (select c.j + b.k from sjb b left join sjc c on b.i = c.i where b.j is not distinct from a.j);
select count(*), sum(i) from sja a where a.i in (select b.i from sjb b left join sjc c on b.i = c.i and c.j = a.j where c.j is null);
select count(*), sum(i) from sja a where a.i in (select x from (select b.j, coalesce(c.j, 3) as x from sjb b left join sjc c on b.i = c.i) s where s.j = a.j);
-- The condition above the outer join does not reduce the rows of the index scan in it.
create index on sjc (i);
explain (costs off) select b.i from sjb b left join sjc c on b.i = c.i where c.j is null;
drop table sja, sjb, sjc;
