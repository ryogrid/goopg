-- a sublink reads an output of a pulled-up subquery that is a value of an outer query
create schema rn; set search_path=rn; create table c (id int, m int); create table e (k int, b int); create table d(x int); insert into c values (1,1),(2,0); insert into e values (5,1),(6,0); insert into d values (1);
select t1.id, x.m from c t1, lateral (select (select max(k) from e z where z.b = t7.v) as m from (select t1.m as v from d t8) t7) x order by 1;
select t1.id, x.m from c t1, lateral (select (select max(k) from e z where z.b = t7.v) as m from (select t1.m as v) t7) x order by 1;
select t1.id, (select x.m from (select (select max(k) from e z where z.b = t7.v) as m from (select t1.m as v from d t8) t7) x) from c t1 order by 1;
select t1.id, x.m from c t1, lateral (select 1 as m from (select t1.m as v from d t8) t7 where exists (select 1 from e z where z.b = t7.v and z.k = 5)) x order by 1;
select t1.id, x.m from c t1, lateral (select 1 as m from (select t1.m as v from d t8) t7 where 5 in (select k from e z where z.b = t7.v)) x order by 1;
select t1.id, t1.m in (select (select count(k) from e z where z.b = t4.v) as v from (select t1.m as v from d t5) t4) from c t1 order by 1;
select t1.id, t1.m not in (select (select count(k) from e z where z.b = t4.v) from (select x, t1.m as v from d t5) t4) from c t1 order by 1;
select t1.id, t1.m in (select t4.k from (select t1.m as k from d) t2, lateral (select t2.k as k, t5.x from d t5) t4) from c t1 order by 1;
select t1.id, x.r from c t1, lateral (select (select t7 from e limit 1) as r from (select t1.m as v, x + t1.id as w from d t8) t7) x order by 1;
select t1.id, x.m from c t1 left join lateral (select (select sum(k + t7.w) from e z where z.b = t7.v) as m from (select t1.m as v, x + t1.id as w from d t8) t7) x on true order by 1;
select t1.id, x.m from c t1, lateral (select (select (select max(k + t7.v) from e y where y.b = z.b) from e z where z.b = t7.v) as m from (select t1.m as v from d t8) t7) x order by 1;
set client_min_messages=warning; drop schema rn cascade;
