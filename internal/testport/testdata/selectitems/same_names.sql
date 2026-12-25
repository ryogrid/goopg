-- columns with one name of two tables are different in windows, keys and aggregates
create table n1 (id int primary key, k int, s text);
create table n2 (id int primary key, k int, s text);
insert into n1 select i, i % 4, chr(97 + i % 3) from generate_series(1, 12) i;
insert into n2 select i, 10 - i, chr(97 + i % 2) from generate_series(1, 12) i;
analyze n1, n2;
select n1.id, sum(n1.k) over (order by n1.id), sum(n2.k) over (order by n1.id) from n1 join n2 using (id) order by 1;
select n1.id, count(*) filter (where n1.k > 2) over w, count(*) filter (where n2.k > 2) over w from n1 join n2 using (id) window w as (order by n1.id) order by 1;
select n1.id, rank() over (partition by n1.s order by n1.id), rank() over (partition by n2.s order by n1.id) from n1 join n2 using (id) order by 1;
explain (costs off, verbose) select rank() over (partition by n1.s order by n1.id), rank() over (partition by n2.s order by n1.id) from n1 cross join n2;
select n1.id, sum(n1.k) over (order by n1.id rows n1.id - n1.id preceding), sum(n1.k) over (order by n2.id) from n1 join n2 using (id) order by 1;
select n1.id, sum((select n1.k)) over w, sum((select n2.k)) over w from n1 join n2 using (id) window w as (order by n1.id) order by 1;
select n1.s, rank() over (order by sum(n1.k), n1.s), rank() over (order by sum(n2.k), n1.s) from n1 join n2 using (id) group by n1.s order by 1;
select max(n1.k) over (order by n1.id) + 1, max(n2.k) over (order by n1.id) + 1 from n1 join n2 using (id) order by max(n2.k) over (order by n1.id) desc, 1;
select * from (select n1.id, n1.s as s1, n2.s as s2, count(*) over (partition by n1.s) from n1 join n2 using (id)) x where s2 = 'a' order by 1;
-- one column with and without the name of its table
select id, sum(k) over w, sum(n1.k) over (order by n1.id) from n1 window w as (order by id) order by sum(n1.k) over (order by id), n1.id;
explain (costs off) select sum(k) over w, sum(n1.k) over (order by n1.id) from n1 window w as (order by id);
-- in subqueries
select (select n1.k), (select n2.k), count(*) from n1 join n2 using (id) group by (select n1.k), (select n2.k) order by 1, 2;
select (select n1.k), (select n2.k), count(*) from n1 join n2 using (id) group by rollup ((select n1.k), (select n2.k)) order by 1, 2, 3;
select (select k), count(*) from n1 group by (select n1.k) order by 1;
-- DISTINCT and ORDER BY of an aggregate
select count(distinct n1.k order by n2.k) from n1 join n2 using (id);
select array_agg(distinct n1.k order by k) from n1;
