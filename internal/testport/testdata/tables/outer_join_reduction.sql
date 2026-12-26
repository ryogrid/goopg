-- An outer join in a subquery is reduced by the conditions above that, as if the
-- subquery had been pulled up before. FULL JOIN with an inequality alone cannot be
-- executed, so these statements need it.
create table a (id int, x int, y int);
create table b (id int, x int, y int);
create table c (id int, x int, y int);
insert into a select g, g % 7, nullif(g % 5, 0) from generate_series(1, 20) g;
insert into b select g, g % 6, nullif(g % 4, 0) from generate_series(5, 30) g;
insert into c select g, g % 3, nullif(g % 9, 0) from generate_series(1, 15) g;
analyze;
explain (costs off) select count(*) from c, (select a.id, a.y, b.x from a full join b on a.x = b.id) d where d.y = c.y;
select count(*) from c join (select a.id, a.y from a full join b on a.x <= b.id) d on d.y = c.y;
select count(*) from c a, (select a.id, a.y, b.y as z from a full join b on a.x <= b.id) d where d.z = a.y and d.id > 3;
select count(*) from c where exists (select from (select a.id, a.y from a full join b on a.x <= b.id) d where d.y = c.y);
select count(*) from c where y in (select a.y from a full join b on a.x <= b.id);
select count(*) from c where y not in (select a.y from a full join b on a.x <= b.id);
select count(*) from c join a on exists (select from a a1 full join b on a1.x <= b.id where b.y = c.y);
select count(*) from c left join (select d.y from (select a.y, b.x from a full join b on a.x <= b.id) d where d.x = 3) e on e.y = c.y;
select count(*) from c left join (select a.y, b.x, 5 as k from a full join b on a.x <= b.id) e on e.y = c.y and e.x = 2;
select count(*) from (select d.id, e.x from (select distinct id, x from a) d full join b e on d.x < e.id) f where f.id in (select id from c);
select count(*) from c left join (a full join (select b.id, c.y from b full join c on b.x < c.x) d on a.id = d.y) on a.y = c.y and d.id = 6;
-- not reduced
select count(*) from c left join (select a.y, b.x from a full join b on a.x <= b.id) e on true;
select count(*) from (select a.y, b.x from a left join b on a.id = b.id) d where d.x is null;
select count(*) from c left join (select a.id, b.id as bid from a left join b on a.id = b.id) d on d.id = c.id and d.bid is null;
drop table a, b, c;
