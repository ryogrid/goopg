-- a sublink within a sublink, whose LEFT JOIN is an inner one: planning did not end
create schema rn; set search_path=rn; create table c (id int, m int); create table d(id int); create table e (b int);
insert into c values (1,1),(2,2),(3,null),(4,4); insert into d values (1),(2),(4); insert into e values (1),(2),(2),(null);
set statement_timeout='5s';
select * from c t7 where t7.m in (select t9.b from e t9 where t9.b in (select t7.m from d t11 left join c t12 on t11.id = t12.m where t12.m > 1)) order by 1;
select * from c t7 where t7.m in (select t10.b from (select b from e group by b) t10 where t10.b in (select t7.m from d t11 left join c t12 on t11.id = t12.m where t12.m > 1)) order by 1;
select * from c t7 where exists (select 1 from e t9 where t9.b = t7.m and t9.b in (select t7.m from d t11 left join c t12 on t11.id = t12.m where t12.m > 1)) order by 1;
select * from c t7 where not exists (select 1 from e t9 where t9.b = t7.m and exists (select 1 from d t11 left join c t12 on t11.id = t12.m where t12.m = t7.m and t12.m > t9.b - 1)) order by 1;
select * from c t7 where t7.m in (select t9.b from e t9 where t9.b in (select t7.m from d t11 left join c t12 on t11.id = t12.m where t12.m in (select t7.id from c t1 left join d t2 on t1.id = t2.id where t2.id > 0))) order by 1;
set client_min_messages=warning; drop schema rn cascade;
