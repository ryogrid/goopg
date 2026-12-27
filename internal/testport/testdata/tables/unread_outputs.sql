create table a(id int, k int, m int); insert into a values (1,1,1), (7,1,2); create table b(id int, k int, m int); insert into b values (1,1,1),(7,2,2); create table c(id int, m int); insert into c values (1,1);
-- a name that is that of a table, an output or a column of another table reads no output
select t1.id from (select id, 1/(id-7) as t2 from a offset 0) t1 left join a t2 on t1.id = t2.id;
select t1.id as x from (select id, 1/(id-7) as x from a offset 0) t1;
select t1.id, t2.k from (select id, 1/(id-7) as k from a offset 0) t1 join a t2 on t1.id = t2.id;
select t1.id, t2.* from (select id, 1/(id-7) as k from a offset 0) t1 join a t2 on t1.id = t2.id;
select t1.id from (select id, 1/(id-7) as b from a offset 0) t1 where exists (select from b where b.id = t1.id);
select t1.id from (select id, 1/nullif(sum(id-7), 0) as k, 1/(id-7) as b from a group by id offset 0) t1 join b on b.id = t1.id and b.k > 0;
select t1.id from (select a.id, b as r, 1/(a.id-7) as a from a left join b on a.id = b.id left join c on c.m = b.m) t1 left join a t2 on t1.id = t2.id;
-- but these do
select x.k from ((select id, 1/(id-7) as k from a offset 0) t1 join c on t1.id = c.id) x;
select x.id from ((select id, 1/(id-7) as k from a offset 0) t1 join c on t1.id = c.id) x where x.k < 0;
select x.* from ((select id, 1/(id-7) as k from a offset 0) t1 join c using (id)) x;
select x from ((select id, 1/(id-7) as k from a where id < 7 offset 0) t1 join c using (id)) x;
select t1.id from (select id, 1/(id-8) as z from a offset 0) t1 join (select id as z from a union all select 0) t2 using (z);
select t1.id from (select id, 1/(id-8) as z from a offset 0) t1 order by t1.z, id;
select t1.id as z from (select id, 1/(id-8) as y from a offset 0) t1 order by y, z;
select t1.id from (select id, -id as z from a offset 0) t1 order by z;
select t1.id from (select id, id = 7 as z from a offset 0) t1 where z;
select t1.id from (select id, id = 7 as z from a offset 0) t1 where t1.z;
select (select t2.z + t1.z from b t2(z) where t2.z = 1) from (select id, id * 2 as z from a offset 0) t1;
select t1.z(t1) from (select id, id * 2 as z from a offset 0) t1;
select z(t1) from (select id, id * 2 as z from a offset 0) t1;
select t2.id from a t2 where t2.id in (select t1.z from (select id, id * 1 as z from a offset 0) t1);
select t2.id from a t2 where exists (select from (select id, id * 1 as z from a offset 0) t2 where t2.z = 7);
select j.z from (a t2 join (select id, id * 1 as z from a offset 0) t1 on t1.id = t2.id) as j;
select u.id from a t2 join (select id, id * 1 as z from a offset 0) t1 using (id) as u;
