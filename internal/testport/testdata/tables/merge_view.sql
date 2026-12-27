-- MERGE into a view is the same join, with the names, the condition and the check of the view.
create table b (id int primary key, x int, y int, t text default 'dt'); insert into b select i, i%3, 10-i, 'b'||i from generate_series(1,9) i; create table s (id int, x int); insert into s values (1,10),(2,20),(5,50),(8,80),(20,1),(21,2),(null,3); analyze b; analyze s;
create view swp as select y as x, x as y, id as t, t as id, id+100 as e from b where id<>8;
create view vv as select t as k, x as val, e from swp where y>0 with cascaded check option;
create view sq as select id, x from b where id in (select id from s where x<60) and exists (select 1 from s where s.id=b.id);
create view st as select * from b; create view vo with (security_barrier) as select id, x as z from b where x<2;
-- 1 swapped names
begin; merge into swp using s on t=s.id when matched and y=1 then update set x=s.x, y=swp.y+5 when matched then delete when not matched then insert (t,x,id) values (s.id,s.x,'new') when not matched by source and t>6 then update set id=swp.id||e returning merge_action(), swp.*, s.*, old, new.e; select * from b order by id; rollback;
begin; with m as (merge into swp v using (select id, max(x) mx from s group by id) s on v.t=s.id and v.e>101 and v.y between 0 and 5 when matched then update set x=mx returning v, v.t, mx, v.ctid is null c, v.tableoid::regclass) select * from m order by 2; rollback;
-- 2 view of view
begin; with m as (merge into vv using s on k=s.id when matched then update set val=val+1 returning merge_action() a, vv.*, s.x) select * from m order by 2; rollback;
-- 3 sublinks in the view
begin; with m as (merge into sq using s on sq.id=s.id when matched then update set x=s.x when not matched and s.id is not null then insert values (s.id+50,s.x) when not matched by source then delete returning merge_action() a, sq.*, s) select * from m order by 2; select * from b order by 1; rollback;
-- 4 the same names in the source
begin; with m as (merge into st using b on st.id=b.id+1 when matched then update set y=b.x, x=(select count(*) from b where b.id>st.id) when not matched then insert values (b.id+1,0,0) returning merge_action() a, st.*, b.*) select * from m order by 2; rollback;
begin; with m as (merge into st b using st on b.id=st.id and st.x=1 when matched then delete returning b.*) select * from m order by 1; rollback;
begin; with m as (merge into st using (select b.id, s.x from b left join s using (id)) q on st.id=q.id and st in (select z from st z) when matched and q.x is not null then update set t=st::text returning st.id, st.t) select * from m order by 1; rollback;
-- 5 barrier
begin; with m as (merge into vo using s on vo.id=s.id when matched then update set z=0 when not matched and s.id>10 then insert values (s.id,1) returning merge_action() a, vo.*) select * from m order by 2; rollback;
-- 6 system columns and errors
begin; merge into st using s on st.id=s.id and st.ctid is not null when matched and s.id=1 then update set x=0 returning st.ctid is null, old.ctid=new.ctid, st.xmin is null; rollback;
merge into swp using s on swp.t=s.id when matched then update set e=1; merge into swp using s on swp.b=s.id when matched then delete; merge into st using s on b.id=s.id when matched then delete; merge into st v using s on st.id=s.id when matched then delete; merge into swp using s on t=s.id when not matched by source then update set x=s.x; merge into swp using s on t=s.id when not matched then insert (t) values (swp.t);
-- 7 aggregated source, params
prepare p(int) as merge into swp using (values ($1)) q(i) on swp.t=q.i when matched then update set x=swp.x*2 when not matched then insert (t) values (q.i) returning merge_action(), swp.*; begin; execute p(3); execute p(30); execute p(3); execute p(4); execute p(5); execute p(6); execute p(7); rollback;
drop table b, s cascade;
create table p (a int, b int) partition by range (a); create table p1 partition of p for values from (0) to (10); create table z (a int, b int) partition by range (a); insert into p values (1,1),(2,2);
begin; merge into only p using generate_series(1,3) g on a=g when matched then delete when not matched then insert values (g,9) returning merge_action(), p.*; select * from p order by 1,2; rollback;
begin; merge into only p using generate_series(1,3) g on a=g when matched then delete; rollback;
begin; merge into z using generate_series(1,3) g on a=g when matched then delete returning g; merge into z using generate_series(1,3) g on a=g when not matched then do nothing; merge into z using generate_series(1,3) g on a=g when not matched by source then delete; merge into z using generate_series(1,3) g on a=g when not matched then insert values (g,1); rollback;
begin; merge into p using p1 on p.a=p1.a when matched and p.a=1 then update set b=p1.b+10 when matched then do nothing returning p.*, p1.*; rollback;
create temp table tt (a int, b int); insert into tt values (1,1); merge into tt using p on tt.a=p.a when matched then update set b=5 when not matched then insert values (p.a,p.b); select * from tt order by 1; drop table tt;
