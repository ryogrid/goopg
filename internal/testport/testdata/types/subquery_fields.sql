-- a field, a star or an element of a scalar subquery
create type pt as (x int, t text); create type nest as (p pt, a int[]);
create table a(id int, p pt); insert into a values (1, '(1,a)'), (2, '(2,)'), (3, null);
select (select p from a where id = 1).t || 'x', ((select row(p, '{1,2}')::nest from a where id = 1)).p.t, ((select p from a where id = 1)).x + 1;
select (select p from a where id = 1).*, ((select p from a where id = 2)).*;
select (((select p from a where id = 1))).x, (select '{1,2}'::int[])[1], ((select '{1,2}'::int[]))[2];
select a.id from a where (select a.p).t = 'a' order by (select a.p).t;
select (select 1).x;
select ((select 1)), ((select 1) union (select 2) limit 1), (((select 1))) + 1;
create view v as select (select a.p).x as x, ((select a.p)).t from a;
select * from v order by 1;
