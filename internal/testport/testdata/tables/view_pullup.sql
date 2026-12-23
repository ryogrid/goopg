-- Views that can be pulled up are planned like subqueries: conditions reach the
-- tables, and names, rows and privileges stay those of the view.
create table q(a int, b text, c int not null); insert into q values (1,'x',1),(2,'y',2),(3,null,3); create table r(a int, d int); insert into r values (1,10),(5,50);
create view v as select a, b, c+1 as c1 from q; create view v2(x,y) as select v.a, r.d from v left join r on v.a = r.a; create view v3 as select * from v2 where x < 3; create view vc as select 1 as one, a, coalesce(b,'none') as cb from q;
select v from v order by a; select v.* from v order by 1; select public.v.a from v order by 1; select public.v.a from public.v order by 1; select count(v) from v; select v is null from v order by a; select (v).c1 from v order by 1;
select * from r left join vc on r.a = vc.a order by 1; select * from r left join v on r.a = v.a order by 1; select * from vc full join r on r.a = vc.a order by 3, 4; select r.a, vc.one from r left join vc on r.a = vc.a where vc.one is null;
select * from v3 order by 1; select * from v3 t(m) order by m; select t.m, t.y from v3 t(m) where m = 1; select v.a from v natural join r; select * from v join r using (a);
select * from v a, v b where a.a = b.c1 order by 1; select tableoid from v; select ctid from v; select xmin from v; select nope from v; select v.nope from v; select q.a from v;
select a from v where a in (select x from v2 where y is not null); select a, (select max(d) from r where r.a = v.a) from v order by a; select * from v where exists (select 1 from v3 where x = v.a) order by 1;
select * from v for update; select a from v for share of v; begin; select a from v where a = 1 for update nowait; commit;
select c1, count(*) from v group by c1 order by 1; select distinct one from vc; select a, c1 from v group by a, c1 order by 1; select b, c1 from v order by b desc nulls last, c1;
create view va as select a, count(*) over () n from q; select * from va where a = 1; create view vr as select random() as x, a from q; select count(*) from (select x, x as y from vr) s where x = y; create view vg as select generate_series(1,2) g, a from q; select * from vg where a = 1 order by 1;
with v as (select 7 as a) select * from v; 
create role vpu1; create role vpu2; create view w as select a from q; alter view w owner to vpu1; grant select on w to vpu2; set role vpu2; select * from w; select * from q; reset role; grant select on q to vpu1; set role vpu2; select * from w order by 1; select * from w where a = 1; select w.a from w join w x on w.a = x.a order by 1; select * from q; reset role;
create view wi with (security_invoker) as select a from q; grant select on wi to vpu2; create view wo as select a from wi; alter view wo owner to vpu1; grant select on wo to vpu2; set role vpu2; select * from wi; select * from wo; reset role; grant select on wi to vpu1; set role vpu2; select * from wo; reset role;
create function leak(int) returns bool language plpgsql cost 0.0001 as $$ begin raise notice 'saw %', $1; return true; end $$; create view sb with (security_barrier) as select a from q where a < 2; create view sb2 as select a from sb; select * from sb where leak(a); select * from sb2 where leak(a);
prepare s as select * from v where a = $1; execute s(1); drop view v3; create or replace view v as select a, b, c+100 as c1 from q; execute s(1); alter table q add column z int default 5; select * from v order by 1; alter table q rename column b to bb; select * from v order by 1; alter view v rename column b to beta; select beta from v where a = 1; select * from v2 order by 1;
select a from v tablesample system (100); select * from v v1 join lateral (select v1.a + v.a as s from v) l on true order by 1, 4; select * from v, lateral (select * from r where r.a = v.a) z;
create materialized view m as select * from v; select * from m order by 1; select * from only v order by 1; create view vself as select * from pg_class where relname = 'q'; select relname, relkind from vself;
select pg_typeof(v) from v limit 1; select pg_typeof(z) from v z limit 1; select (z).* from v z order by 1; create function fv(v) returns int language sql as 'select ($1).a * 2'; select fv(v) from v order by 1; select (select v.a) from v order by 1; select (select public.v.a) from v order by 1; select public.v.* from v order by 1; select array_agg(v order by a) from v; select public.v from v;

-- plans
create table p(a int, b int, t text) partition by list(a); create table p1 partition of p for values in (1); create table p2 partition of p for values in (2);
insert into p select 1+i%2, i, 'x'||i from generate_series(1,1000) i; create index on p1(b); create index on p2(b); analyze p; analyze p1; analyze p2;
create view pv as select a, b, t from p; create view pvv as select a, b+0 as c, b, upper(t) as u from pv where b > 5;
explain (costs off) select * from pv where b = 7;
explain (costs off) select * from pv where a = 1 and b = 7;
explain (costs off) select * from pvv where c = 7;
explain (costs off) select * from pvv where a = 1 and c = 9 and u = 'X9';
select * from pvv where a = 2 and b = 9; select * from pvv where a = 1 and b < 9 order by b;
drop owned by vpu1, vpu2; drop role vpu1, vpu2;
