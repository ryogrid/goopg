-- A column name that a table has twice.
create temp table b(id int, a int); insert into b values (1,11),(3,31);
create temp table c(id int, z int); insert into c values (1,12),(3,32);
select y.a from (b join c on b.id=c.id) y(a);
select a from (b join c on b.id=c.id) y(a);
select y.* from (b join c on b.id=c.id) y(a) order by 1;
select a from (select * from b) y(a);
select y.z from (b join c on b.id=c.id) y(a) where y.a=1;
select s.a from (select 1 a, 2 a) s;
with s as (select 1 a, 2 a) select s.a from s;
select a from (select 1 a, 2 a) s;
select (select s.a) from (select 1 a, 2 a) s;
select s.* from (select 1 a, 2 a) s;
select s.a from (values (1,2)) s(a,a);
select a.a from (select 1 a, 2 a) a;
select s.a from (select 1 a) q, (select 1 a, 2 a) s;
select 1 from (select 1 a, 2 a) s order by s.a;
