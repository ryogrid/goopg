-- a sublink that became a join reads the whole row of a table that a key can be scanned of
create schema rn; set search_path=rn; create table c (id int, k int, v int, m int); create table d (id int primary key, a int, m int); create table e(k int);
insert into c select i, i%4, nullif(i*3%7,5), i%3 from generate_series(1,9) i; insert into d select i, i%5, nullif(i%4,2) from generate_series(2,11) i; insert into e values (1);
create view jv as select x.id, y.a as k, y.m as v from c x left join d y on x.id = y.id;
select k from e where exists (select 1 from (select b, case when t10 is null then 0 end from jv t10(id, b, c)) t9(v, y) where case when t9.y > 1 then t9.y end < t9.y);
select k from e where exists (select 1 from (select k, case when t10 is null then 0 end from jv t10) t9(v, y) where case when t9.y > 1 then t9.y end < t9.y);
select k from e where exists (select 1 from (select k, case when t10 is null then 0 else 1 end from jv t10) t9(v, y) where y < v);
select k from e where exists (select 1 from jv t9 where case when t9 is null then 0 else 1 end < t9.k);
select k from e where exists (select 1 from c x left join d y on x.id = y.id where case when y is null then 0 else 1 end < y.a);
select k from e where exists (select 1 from c x left join d y on x.id = y.id where case when y is null then 0 else 1 end < x.k);
select k from e where k in (select case when y is null then 0 else 1 end from c x left join d y on x.id = y.id where case when y is null then 0 else 1 end < x.k);
set client_min_messages=warning; drop schema rn cascade;
