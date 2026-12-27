-- MERGE and UPDATE with rows of the source
create schema mr1; set search_path=mr1; create table s1 (a int, d int); insert into s1 values (1,2); create table l (a int, z int); insert into l values (1,0);
merge into l using (select s, a from s1 s) q on q.a=l.a when matched then update set z=(q.s).d returning l.*, q.s;
merge into l using (select s, a from s1 s offset 0) q on q.a=l.a when matched and (q.s).d=2 then update set z=(q.s).d+1 returning l.*, (q.s).a;
merge into l using s1 q on q.a=l.a when matched then update set z=(q).d+2 returning l.*, q, (l).z;
merge into l using (select row(a,d)::s1 s, a from s1) q on q.a=l.a when not matched by source then delete when matched then update set z=(q.s).d+3 returning l.*, q.s;
update l set z=(q.s).d from (select s, a from s1 s) q where q.a=l.a returning l.*, q.s, (q.s).d;
merge into l using (select s, a from s1 s) q on (q.s).a=l.a when matched then do nothing when not matched then insert values ((q.s).a,(q.s).d) returning l.*, q.s;
