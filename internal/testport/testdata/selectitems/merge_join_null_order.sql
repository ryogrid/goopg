-- a merge join keeps the order of its outer side, also for rows with a NULL in a later key
create table m1(a int, b int); create table m2(a int, b int);
insert into m1 values (1,1),(1,null),(2,2),(2,null),(3,1),(null,1),(null,null); insert into m2 values (1,1),(2,3),(2,2),(null,1),(4,null);
set enable_hashjoin=off; set enable_nestloop=off;
select m1.a, m1.b, m2.a from m1 left join m2 on m1.a = m2.a and m1.b = m2.b order by m1.a;
select m1.a, count(*) from m1 left join m2 on m1.a = m2.a and m1.b = m2.b group by m1.a;
select m1.a, m1.b, m2.a from m2 right join m1 on m1.a = m2.a and m1.b = m2.b order by m1.a;
select m1.a, m1.b, m2.a from m2 full join m1 on m1.a = m2.a and m1.b = m2.b order by m1.a, m2.a;
select m1.a, m1.b from m1 where not exists (select from m2 where m1.a = m2.a and m1.b = m2.b) order by m1.a;
select m1.a, m1.b, m2.a from m1 left join m2 on m1.a = m2.a and m1.b = m2.b order by m1.a, m1.b;
select m1.a, m1.b, m2.a from m1 left join m2 on m1.b = m2.b and m1.a = m2.a order by m1.b, m1.a;
select m1.a, m1.b, m2.a from m1 left join m2 on m1.a = m2.a and m1.b = m2.b order by m1.a desc nulls last, m1.b;
select m1.a, m1.b, m2.a from m1 left join m2 on m1.a = m2.a and m1.b = m2.b order by m1.a desc, m1.b desc;
select m1.a, m1.b, m2.a from m1 join m2 on m1.a = m2.a and m1.b = m2.b order by m1.a desc, m1.b;
-- the same with runs on disk
create table m3 as select i % 400 as a, nullif(i % 7, 3) as b, repeat('x', 100) as c from generate_series(1, 6000) i;
insert into m3 select null, i % 3, 'n' from generate_series(1, 50) i;
create table m4 as select i % 500 as a, nullif(i % 5, 2) as b from generate_series(1, 2000) i;
analyze m3; analyze m4; set work_mem = '64kB';
select count(*), count(x), sum((a < before)::int) as out_of_order, sum((a is not null and after_null = 1)::int) as after_null from (
  select a, x, lag(a) over () as before, lag((a is null)::int) over () as after_null from (
    select m3.a, m4.a as x from m3 left join m4 on m3.a = m4.a and m3.b = m4.b order by m3.a offset 0) s) t;
select count(*), count(m4.a), count(m3.a) from m3 full join m4 on m3.a = m4.a and m3.b = m4.b;
select count(*) from (select m3.a from m3 left join m4 on m3.a = m4.a and m3.b = m4.b group by m3.a) s;
