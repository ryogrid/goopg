-- fields of a column of a subquery that is the row of a relation
create schema fs; set search_path=fs; create table s1 (a int not null, d int, x text); insert into s1 values (1,2,'p'),(3,null,'q'); alter table s1 drop column x; alter table s1 add y text default 'w'; create table l (a int, z int); insert into l values (1,0),(2,0);
select (q.s).d, (q.s).y, q.s from l, (select s, a from s1 s) q where q.a=l.a;
select l.a, (q.s).d, (q.s).y, (q.s).a, q.s is null from l left join (select s, a from s1 s) q on q.a=l.a order by 1;
select (fs.s1).* from fs.s1 order by 1; select (s1).* from fs.s1 order by 1;select (s1.*).* from fs.s1 order by 1; select (q.s).*, l.a from l left join (select s, a from s1 s) q on q.a=l.a order by l.a;
select (q.s).nope from l, (select s, a from s1 s) q where q.a=l.a;
select (q.s).d from (select s from s1 s) q order by 1; select (q.s).* from l, (select s, a from s1 s) q where q.a=l.a;
select (x.q).b from (select q from (select a, d as b from s1) q) x order by 1;
select (x.q).b, l.a from l, (select q, q.a from (select a, d as b from s1) q) x where x.a=l.a;
select (x.q).f1 from l, (select q, q.a from (select a, d as b from s1) q) x where x.a=l.a;
select ((x.w).s).d from (select w from (select s, 1 k from s1 s) w) x order by 1;
select sum((q.s).d), (q.s).a from l join (select s, a from s1 s) q on true group by (q.s).a order by 2; select l.a from l where exists (select 1 from (select s from s1 s) q where (q.s).a=l.a);
update l set z=(q.s).d from (select s, a from s1 s) q where q.a=l.a returning l.*, (q.s).y; delete from l using (select s, a from s1 s) q where q.a=l.a and (q.s).d=2 returning (q.s).d;
create type ct as (p int, q s1); create table c (v ct); insert into c values (row(1,row(5,6,'z'))); select ((x.v).q).d, (x.v).p from (select v from c) x, l; select ((w.c).v).p from (select c from c) w, l;
create function g(s1) returns int language sql as 'select $1.d'; select g(q.s) from l, (select s, a from s1 s) q where q.a=1; select (g).d from (select s as g from s1 s) q order by 1;
