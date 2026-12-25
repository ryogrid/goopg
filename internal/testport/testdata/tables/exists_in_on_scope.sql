-- A name in an ON clause is not looked up among the relations that are joined later.
create table zt(a int,b int); create table zu(x int,y int,z int); create table zv(p int,q int); create table zut(x int primary key);
insert into zt values (1,1),(2,100),(3,3); insert into zu select g,g,g from generate_series(1,5) g; insert into zv select g,g from generate_series(1,5) g; insert into zut select g from generate_series(1,40) g; analyze zt; analyze zu; analyze zv; analyze zut;
select a, (select count(*) from zv join zu on zv.p=zu.x and exists (select 1 from zut where zut.x=b) join (select 1 b) z on true) from zt order by 1,2;
select a, (select count(*) from zv join zu on zv.p=zu.x and exists (select 1 from zut where zut.x=b) join (select 100 b offset 0) z on true) from zt order by 1,2;
select a, (select count(*) from zv join zu on zv.p=zu.x and b in (select x from zut) join (select 100 b offset 0) z on true) from zt order by 1,2;
select a, (select count(*) from zv join zu on zv.p=zu.x and b = 1 join (select 100 b offset 0) z on true) from zt order by 1,2;
drop table zt, zu, zv, zut;
