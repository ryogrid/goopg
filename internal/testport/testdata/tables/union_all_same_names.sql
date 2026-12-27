-- columns of UNION ALL whose members have the same names in other places
create schema rn; set search_path=rn; create table c (id int, k int, m int); insert into c values (1,2,3); create table p(id int, k int, b int);
select qq from (select t4.id from (select id, t5.v, t5.y from (select id, t6.k v, t6.b y from p t6) t5 where null union all select c.k, c.m, c.id from c) t4(v, id)) qq;
select qq.id from (select t4.id from (select id, t5.v, t5.y from (select id, t6.k v, t6.b y from p t6) t5 where null union all select c.k, c.m, c.m from c) t4(v, id)) qq;
select qq from (select t1.id from (select t2.x m, id from (select t3.id x, id, t3.k + t3.id from (select id, k from c) t3 union all select c.id, c.k, c.id from c) t2 union all select c.k, c.m from c) t1 where t1.m = t1.m offset 0) qq;
select t1.id, t1.m from (select t2.x m, id from (select t3.id x, id, t3.k + t3.id from (select id, k from c) t3 union all select c.id, c.k, c.id from c) t2 union all select c.k, c.m from c) t1 where t1.m > 0 order by 1, 2;
set client_min_messages=warning; drop schema rn cascade;
