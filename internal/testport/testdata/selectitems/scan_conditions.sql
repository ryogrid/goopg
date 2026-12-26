-- Conditions on a column whose name a table of another part of a FULL join has too.
create temp table a(id int, x int); insert into a select i, i%100 from generate_series(1,5000) i; create index on a(x); create index on a(id); analyze a;
create temp table b(id int, y int); insert into b select i, i%100 from generate_series(1,5000) i; create index on b(y); analyze b;
select count(*) from (select 7 x, 1 k) s full join a on s.k=a.id where s.x=7;
select count(*) from (select 7 x, 1 k offset 0) s full join a on s.k=a.id where s.x=7;
select count(*) from (values (7,1),(8,2)) s(x,k) full join a on s.k=a.id where s.x=7;
select count(*) from (values (7,1),(8,2)) s(x,k) full join a on s.k=a.id and a.x<3 where s.x>7;
select count(*), sum(a.id) from generate_series(1,20) x full join a on x=a.id where x=7;
select count(*), sum(a.id) from generate_series(1,20) s(x) full join a on s.x=a.id where s.x in (7,8);
select count(*) from (select y x, id from b offset 0) s full join a on s.id=a.id where s.x=7;
select count(*) from b full join a on b.id=a.id+4990 where a.x=7;
select count(*) from b full join a on b.id=a.id+4990 where a.x in (7,8) and b.y is null;
select count(*) from b full join a on b.id=a.id+4990 where a.x=7 or b.y=3;
select count(*) from b full join a on b.id=a.id+4990 where coalesce(a.x,7)=7;
select count(*) from (a a1 full join a a2 on a1.id=a2.id+4990) where a2.x=7;
select count(*) from (a a1 full join a a2 on a1.id=a2.id+4990) full join b on b.id=a1.id where a1.x=7;
