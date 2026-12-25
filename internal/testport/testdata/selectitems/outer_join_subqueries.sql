-- Subqueries and views that are operands of outer joins are pulled up: results.
set client_min_messages = warning;
create schema outer_subqueries; set search_path to outer_subqueries;
create table a(k int, v int); create table b(k int, w int); create table c(k int, x int);
insert into a values (1,1),(2,null),(3,3),(null,4),(5,5),(5,6);
insert into b values (1,10),(2,20),(null,30),(5,null),(5,50),(6,60);
insert into c values (1,100),(3,300),(5,500),(null,null),(7,700);
create view vb as select k as bk, w from b where w > 10;
create view vbc as select b.k, b.w, c.x from b join c on b.k = c.k where c.x > 100;
create view vl as select a.k, vb.w from a left join vb on a.k = vb.bk;
create view vv as select * from vb where bk <> 6;
-- the WHERE clause of the body on each side
select * from a left join (select k, w from b where w > 10) s on a.k = s.k order by 1, 2, 3, 4;
select * from (select k, w from b where w > 10) s left join a on a.k = s.k order by 1, 2, 3, 4;
select * from (select k, w from b where w > 10) s right join a on a.k = s.k order by 1, 2, 3, 4;
select * from a right join (select k, w from b where w > 10) s on a.k = s.k order by 1, 2, 3, 4;
select * from (select k, w from b where w > 10) s full join a on a.k = s.k order by 1, 2, 3, 4;
select * from (select k, w from b) s full join a on a.k = s.k order by 1, 2, 3, 4;
select * from (select b.k, x from b, c where b.k = c.k and x > 100) s full join a on a.k = s.k order by 1, 2, 3, 4;
-- several joins above
select a.*, s.*, c.* from (select k, w from b where w > 10) s left join a on a.k = s.k right join c on c.k = s.k order by 1, 2, 3, 4, 5, 6;
select a.*, s.*, c.* from a left join (select k, w from b where w > 10) s on a.k = s.k left join c on c.k = s.k order by 1, 2, 3, 4, 5, 6;
select a.*, s.*, c.* from a join (select k, w from b where w > 10) s on a.k = s.k left join c on c.k = s.k order by 1, 2, 3, 4, 5, 6;
select a.*, s.*, c.* from a full join c on a.k = c.k left join (select k, w from b where w > 10) s on s.k = c.k order by 1, 2, 3, 4, 5, 6;
select a.*, t.* from a left join (c left join (select k as sk, w from b where w > 10) s on c.k = s.sk) as t on a.k = t.sk order by 1, 2, 3, 4;
select a.*, c.x, s.w from a left join (c left join (select k as sk, w from b where w > 10) s on c.k = s.sk) on a.k = s.sk order by 1, 2, 3, 4;
-- bodies with joins
select * from a left join vbc on a.k = vbc.k order by 1, 2, 3, 4, 5;
select * from a left join (select b.k, x from b left join c on b.k = c.k) s on a.k = s.k order by 1, 2, 3, 4;
select * from a left join (select b.k, x from b left join c on b.k = c.k where b.w > 10) s on a.k = s.k order by 1, 2, 3, 4;
select * from a left join (select b.k, x from b left join c on b.k = c.k where c.x > 10) s on a.k = s.k order by 1, 2, 3, 4;
select * from a left join (select b.k, x from b left join c on b.k = c.k where c.x is null) s on a.k = s.k order by 1, 2, 3, 4;
select * from a left join vl on a.k = vl.k order by 1, 2, 3, 4;
select * from vl left join vl v2 on vl.k = v2.k order by 1, 2, 3, 4;
select * from a left join vv on a.k = vv.bk order by 1, 2, 3, 4;
-- conditions above
select * from a left join vb on a.k = vb.bk where vb.bk is null order by 1, 2;
select a.k, vb.w from a left join vb on a.k = vb.bk where vb.w is null order by 1, 2;
select * from a left join vb on a.k = vb.bk where vb.w = 50 order by 1, 2;
select * from a left join vb on a.k = vb.bk where vb.w = 50 or vb.w is null order by 1, 2;
select * from a left join vb on a.k = vb.bk where a.k = 5 order by 1, 2, 3, 4;
select * from a left join vb on a.k = vb.bk where coalesce(vb.w, 0) < 30 order by 1, 2, 3, 4;
-- names
select v, s.w from a left join (select k as sk, w from b where w > 10) s on k = sk order by 1, 2;
select v, w from a left join (select k, w from b where w > 10) as s(sk) on k = sk order by 1, 2;
select a.k, b.k, b.w from a left join (select k, w from b where w > 10) b on a.k = b.k order by 1, 2, 3;
select a.k, b.k from (select k from b) a left join (select k from a) b on a.k = b.k order by 1, 2;
select outer_subqueries.vb.w from a left join vb on a.k = outer_subqueries.vb.bk order by 1;
select a.k, s from a left join (select k, w from b where w > 10) s on a.k = s.k order by 1, 2;
select a.k, vb from a left join vb on a.k = vb.bk order by 1, 2;
select a.k, s.*::text from a left join (select k, w from b where w > 10) s on a.k = s.k order by 1, 2;
select a.k, count(s), count(s.*), count(s.k) from a left join (select k, w from b where w > 10) s on a.k = s.k group by a.k order by 1;
select a.k, s.k from a left join (select k, w from b where w > 10) s on a.k = s.k where s is null order by 1, 2;
select s, a.k from (select k, w from b where w > 10) s left join a on a.k = s.k order by 1, 2;
select * from a left join (select k, k as k2, w from b where w > 10) s using (k) order by 1, 2, 3, 4;
select * from a natural left join (select k, w from b where w > 10) s order by 1, 2, 3;
select a.k from a left join (select k, k from b) s on a.v = 1 order by 1;
-- system columns and constants
select a.k, s.t = 'b'::regclass from a left join (select k, tableoid t from b where w > 10) s on a.k = s.k order by 1, 2;
select a.k, s.one from a left join (select k, 1 as one from b where w > 10) s on a.k = s.k order by 1, 2;
-- groups, windows, sublinks
select s.k, count(*), sum(s.w) from a left join vb s(k) on a.k = s.k group by s.k order by 1;
select s.k, s.w, count(*) from a left join vb s(k) on a.k = s.k group by grouping sets ((s.k), (s.w)) order by 1, 2;
select a.k, s.w, rank() over (order by s.w) from a left join vb s(k) on a.k = s.k order by 1, 2;
select a.k, (select max(x) from c where c.k = s.k) from a left join vb s(k) on a.k = s.k order by 1, 2;
select a.k, s.w from a left join vb s(k) on a.k = s.k where exists (select 1 from c where c.k = s.k) order by 1, 2;
select a.k, s.w from a left join vb s(k) on a.k = s.k where not exists (select 1 from c where c.k = s.k) order by 1, 2;
select a.k, s.w from a left join vb s(k) on a.k = s.k and exists (select 1 from c where c.k = s.k) order by 1, 2;
select a.k from a where exists (select 1 from b left join vb on b.k = vb.bk and vb.w = a.v * 10 where b.k = a.k) order by 1;
select a.k, l.* from a left join vb s(k) on a.k = s.k, lateral (select s.k + 1 as n) l order by 1, 2;
with q as (select k, w from b where w > 10) select * from a left join q on a.k = q.k order by 1, 2, 3, 4;
with q as (select k, w from b where w > 10) select * from a left join q on a.k = q.k left join q q2 on q2.k = a.k order by 1, 2, 3, 4, 5, 6;
-- anti joins
select a.k from a left join vb on a.k = vb.bk where vb.bk is null order by 1;
select a.k from a left join vbc on a.k = vbc.k where vbc.k is null order by 1;
select a.k from a left join vbc on a.k = vbc.k where vbc.k is null and a.v > 2 order by 1;
select a.k from a left join (select b.k, c.x from b left join c on b.k = c.k) s on a.k = s.k where s.k is null order by 1;
select a.k from a left join (select b.k, c.x from b left join c on b.k = c.k) s on a.v = s.x where s.x is null order by 1;
select a.k from a left join (select b.k, c.x from b left join c on b.k = c.k) s on a.k = s.k where s.x is null order by 1;
select s.k from (select b.k from b left join c on b.k = c.k where c.k is null) s left join a on a.k = s.k order by 1;
select s.k from (select b.k, c.k as ck from b left join c on b.k = c.k where c.k is null) s left join a on a.k = s.k order by 1;
select a.k, c.x from a left join vb on a.k = vb.bk left join c on a.k = c.k where vb.bk is null order by 1, 2;
select count(*) from a left join vb on a.k = vb.bk where vb.bk is null;
select a.k from a left join vb on a.k = vb.bk where vb.bk is null for update of a;
-- changes and locks
update a set v = s.w from c left join vb s(k) on c.k = s.k where a.k = c.k returning a.*, s.*;
select a.k, s.w from a left join vb s(k) on a.k = s.k order by 1, 2 for update of a;
delete from a using c left join vb s(k) on c.k = s.k where a.k = c.k and s.w is null returning a.*;
