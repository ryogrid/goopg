-- LEFT JOIN to a subquery without equal rows in the join columns, whose columns nobody reads
create schema ljd; set search_path=ljd;
create table m (a int, b int, c text, d bigint, e numeric); insert into m values (1,1,'x',1,1), (2,2,'y',2,2), (2,null,null,null,null), (4,1,'x',3,1.0);
create table r (a int, b int, c text, d bigint, e numeric); insert into r select * from m union all select * from m where a > 1;
explain (costs off) select m.a from m left join (select max(a) as x from r) s on m.a = s.x;
explain (costs off) select m.a from m left join (select a from r group by a) s on m.a = s.a;
explain (costs off) select m.a from m left join (select a, b from r group by a, b) s on m.a = s.a;
select m.a from m left join (select a, b from r group by a, b) s on m.a = s.a order by 1;
select m.a from m left join (select a, b from r group by a, b) s on m.a = s.a and m.b = s.b order by 1;
explain (costs off) select m.a from m left join (select distinct a, b from r) s on m.a = s.a and s.b = m.b;
explain (costs off) select m.a from m left join (select distinct on (a) a, b from r order by a) s on m.a = s.a;
explain (costs off) select m.a from m left join (select a from r union select b from r) s on m.a = s.a;
explain (costs off) select m.a from m left join (select a from r union all select b from r) s on m.a = s.a;
explain (costs off) select m.a from m left join (select a, generate_series(1, 2) as g from r group by a) s on m.a = s.a;
select m.a from m left join (select a, generate_series(1, 2) as g from r group by a) s on m.a = s.a order by 1;
explain (costs off) select m.a from m left join (select count(*) as n from r group by ()) s on m.d = s.n;
explain (costs off) select m.a from m left join (select count(*) as n from r having count(*) > 1) s on true;
-- a function that returns a set in ORDER BY multiplies the rows
select m.a from m left join (select a from r group by a order by generate_series(1, 2)) s on s.a = m.a order by 1;
select m.a from m left join (select max(a) as x from r order by generate_series(1, 2)) s on true order by 1;
select m.a from m left join (select count(*) - 5 as n from r order by generate_series(1, 2)) s on s.n = m.a order by 1;
explain (costs off) select m.a from m left join (select distinct on (a) a from r order by a, generate_series(1, 2)) s on s.a = m.a;
-- the comparison converts the column
explain (costs off) select m.a from m left join (select e from r group by e) s on m.a = s.e;
explain (costs off) select m.a from m left join (select a from r group by a) s on m.d = s.a;
-- a name in GROUP BY is a column of the table first
select m.a from m left join (select b as a from r group by a, b) s on m.a = s.a order by 1;
explain (costs off) select m.a from m left join (select b as z from r group by z) s on m.a = s.z;
-- renamed columns, a view, a subquery in a subquery
explain (costs off) select m.a from m left join (select a, b from r group by a, b) s(b, a) on m.a = s.b and m.b = s.a;
create view v as select b, count(*) as n from r group by b;
explain (costs off) select m.a from m left join v on v.b = m.b;
explain (costs off) select m.a from m left join v w(x, y) on w.x = m.b;
explain (costs off) select m.a from m left join (select b from (select * from r offset 0) q group by b) s on s.b = m.b;
explain (costs off) select q.x from (select a as x, b as y from m where a > 0 offset 0) q left join (select a from r group by a) s on q.x = s.a;
-- the subquery is read elsewhere
select m.a, s.n from m left join (select b, count(*) as n from r group by b) s on m.b = s.b order by 1, 2;
select m.a from m left join (select b, count(*) as n from r group by b) s on m.b = s.b where s.n is null;
select m.a, s from m left join (select b, count(*) as n from r group by b) s on m.b = s.b order by 1, 2;
explain (costs off) select m.a from m left join (select b from r group by b) s on m.b = s.b left join (select a from r group by a) t on t.a = s.b;
-- errors in it remain
select m.a from m left join (select a, max('x'::int) as k from r group by a) s on m.a = s.a;
select m.a from m left join (select max(c) as c from r) s on m.c = s.c and s.c > 1;
select m.a from m left join (select max(a) as x from r) s on s.x = m.a and s.x = 'k';
select m.a from m left join (select a from r group by a) s on s.a = m.a and 1/0 = 1;
create table k (a int primary key);
select m.a from m left join k on k.a = m.a and 1/0 = 1;
-- WITH, and a table of the name of a WITH query
with q as (select a from r) select m.a from m left join (select a from q group by a) s on m.a = s.a order by 1;
with r as (select 'x'::text as a) select m.a from m left join (select a from r group by a) s on m.c = s.a order by 1;
-- in a subquery that reads the row around it
select (select count(*) from m left join (select a from r where a > o.a group by a) s on m.a = s.a) from m o order by 1;
prepare p(int) as select m.a from m left join (select a from r where b = $1 group by a) s on m.a = s.a order by 1;
execute p(1);
-- an equality that the grouping does not know
create function eqm(int, int) returns bool language sql immutable as 'select $1 % 2 operator(pg_catalog.=) $2 % 2';
create operator ljd.= (leftarg = int, rightarg = int, function = eqm);
set search_path = ljd, pg_catalog;
select m.a from m left join (select a from r group by a) s on m.a = s.a order by 1;
set client_min_messages = warning;
drop schema ljd cascade;
