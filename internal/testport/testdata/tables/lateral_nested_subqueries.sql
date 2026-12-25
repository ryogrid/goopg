-- A subquery in the body of a LATERAL one that reads a table on its left is pulled up
-- with it, and conditions reach the tables in it.
create table lna (i int, j int);
create table lnb (i int, j int);
create table lnc (i int, j int);
insert into lna select g, g % 40 from generate_series(1, 400) g;
insert into lnb select nullif(g, 7), g % 30 from generate_series(1, 400) g;
insert into lnc select nullif(g % 50, 9), g % 40 from generate_series(1, 300) g;
create index on lnb (i);
analyze lna, lnb, lnc;
explain (costs off) select * from lna a, lateral (select s.* from (select b.i, c.j from lnb b right join lnc c on b.i = c.i where c.j = a.j) s) s2 where s2.i = 3;
explain (costs off) select * from lna a, lateral (select s.* from (select b.i from lnb b where b.i = a.j) s) s2 where s2.i = 3;
explain (costs off) select * from lna a, lateral (select b.i, c.j from lnb b join lnc c on b.i = c.i and c.j = a.j) s where s.i = 3;
explain (costs off) select 1 from lna a, lateral (select s.* from (select b.i from lnb b where a is not null and b.i = a.i) s) s;
select count(*), sum(a.i), sum(s2.j) from lna a, lateral (select s.* from (select b.i, c.j from lnb b right join lnc c on b.i = c.i where c.j = a.j) s) s2 where s2.i = 3;
select count(*), sum(a.i), sum(s2.j) from lna a, lateral (select s.* from (select b.i, c.j from lnb b right join lnc c on b.i = c.i where c.j = a.j) s) s2;
select count(*), sum(a.i), sum(s2.j) from lna a, lateral (select s.* from (select b.i, c.j + a.i as j from lnb b left join lnc c on b.i = c.i and c.j = a.j where b.j = a.j) s) s2 where s2.i < 90;
select count(*), sum(a.i), sum(s.j) from lna a, lateral (select b.i, c.j from lnb b right join lnc c on b.i = c.i and c.j = a.j) s where s.i = 3;
select count(*), sum(a.i), sum(s.j) from lna a, lateral (select b.i, c.j from lnb b join lnc c on b.i = c.i and c.j = a.j) s where s.i = 3;
select count(*), sum(a.i), count(s.k) from (select i + 1 as i, j from lna) a, lateral (select s.k from (select nullif(b.i, a.i) as k from lnb b where b.j = a.j) s) s where a.i < 30;
select a.i, s.r from lna a, lateral (select s.* from (select a as r, b.i from lnb b where b.i = a.i) s) s where a.i in (6, 7, 8) order by 1;
select count(*), sum(s.i), sum(t.k) from lna a, lateral (select b.i, count(*) from lnb b where b.j = a.j group by b.i) s, (select i + 1 as k from lnc) t where s.i = 3 and t.k = 4;
select count(*), sum(s.i), sum(s.j) from lna a left join lateral (select s.i, s.j + lnc.j as j from (select b.i, a.j + 1 as j from lnb b where b.j = a.j) s, lnc where lnc.i = s.i) s on true where a.i < 50;
-- The same if the nested subquery is an operand of a join.
explain (costs off) select count(*), sum(s.j) from lna a, lateral (select q.* from (select b.i, b.j from lnb b where b.i = a.j) q join lnc c on q.j = c.j) s where a.i < 50;
select count(*), sum(a.i), sum(s.i), sum(s.j), sum(x) from lna a, lateral (select a.j x, q.* from (select a.i, b.j from lnb b) q right join lnc c on q.j = c.j) s where a.i < 10 and s.j = 3;
select count(*), sum(a.i), sum(s.i), sum(s.j) from lna a, lateral (select q.* from (select a.i, b.j from lnb b where b.i < 20) q right join lnc c on q.j = c.j) s where a.i < 10;
select count(*), sum(a.i), sum(s.i), sum(s.j) from lna a, lateral (select q.* from lnc c left join (select a.i + coalesce(b.i, 0) as i, b.j from lnb b where b.i < 20) q on q.j = c.j) s where a.i < 10;
select count(*), sum(a.i), sum(s.i), sum(s.j) from lna a, lateral (select q.* from (select b.i, b.j from lnb b where b.i = a.j) q right join lnc c on q.j = c.j) s where a.i < 50;
select count(*), sum(a.i), sum(s.i), sum(s.j) from lna a, lateral (select q.* from (select b.i, b.j from lnb b where b.i = a.j) q join lnc c on q.j = c.j) s where a.i < 50;
select count(*), sum(a.i), sum(s.i), sum(s.j) from (select i + 1 as i, j from lna) a, lateral (select q.i, q.j from (select a.i + b.i as i, b.j from lnb b) q join lnc c on q.j = c.j and c.i < a.j) s where a.i < 10;
select count(*), sum(s.i), sum(s.j) from (select i + 1 as i, j from lna) a join lnc d on d.i = a.i, lateral (select q.i, q.j, r.n from (select d.j + b.i as i, b.j from lnb b) q join lnc c on q.j = c.j, (select count(*) as n from lnb where lnb.i < a.i) r) s where a.i < 10;
select count(*), sum(s.i), sum(s.j) from lna a, lateral (select q.* from (select i, j from lnb b) q left join lnc c on q.j = c.j) s where a.i < 10 and s.i < 20;
drop table lna, lnb, lnc;
