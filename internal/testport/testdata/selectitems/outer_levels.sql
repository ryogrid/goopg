-- What an ON clause, a LATERAL item and a sublink below them read of the query outside.
create temp table a(id int, x int); insert into a values (1,10),(2,20),(4,40);
create temp table b(id int, y int); insert into b values (1,11),(3,31),(4,41);
create temp table c(id int, z int); insert into c values (1,12),(3,32),(5,52);
create temp table d(k int, z int); insert into d values (1,100),(5,500);
select a.id from a where exists (select 1 from b, c join d on c.z<d.z and c.id=a.id) order by 1;
select a.id, (select count(*) from b, c full join d on c.z=d.z and c.id=a.id) from a order by 1;
select a.id, (select count(*) from b, c left join d on c.z<d.z and c.id=a.id) from a order by 1;
select a.id, (select count(*) from b join (c full join d on c.z=d.z and c.id=a.id) on true) from a order by 1;
select a.id, (select count(*) from b left join (c left join d on c.z<d.z and c.id=a.id) on b.id=c.id) from a order by 1;
select a.id, (select sum(d.k) from b full join (c left join d on c.z<d.z and c.id=a.id) on b.id=c.id) from a order by 1;
select a.id, (select count(*) from b join c on b.id=c.id and c.id=a.id join lateral (select a.x+c.z+b.y as q) s on q>0) from a order by 1;
select a.id, (select count(*) from b, generate_series(1,b.id) g join c on g=c.id and c.id=a.id) from a order by 1;
select a.id, (select count(*) from b, c left join lateral (select b.y+c.z+a.x as q) s on s.q>a.x+30 and c.id=a.id) from a order by 1;
select a.id from a where a.id in (select c.id from b, c left join d on c.id=d.k and c.id=a.id and exists (select 1 from b b2 where b2.id=a.id and b2.id=c.id)) order by 1;
select a.id, (select count(*) from b, c left join lateral (select b.y+c.z+a.x as q) s on s.q>a.x and c.id>0) from a order by 1;
