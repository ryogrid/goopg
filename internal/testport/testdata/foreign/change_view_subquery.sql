-- UPDATE and DELETE through a view with subqueries in FROM: their conditions know the names of the view
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN EXECUTE format('CREATE SERVER lo FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); END $$;
CREATE USER MAPPING FOR CURRENT_USER SERVER lo OPTIONS (user 'postgres', password_required 'false');
create table b (a int, c int, d text); insert into b select i, i%4, 'd'||i from generate_series(1,10) i; create table l (a int, c int); insert into l select i, i%3 from generate_series(1,8) i;
create foreign table f (a int, c int, d text) server lo options (table_name 'b'); create view v as select a as x, c as a, d as c from f where c<9; create view w as select * from f; create view lv as select a as x, c as a, d as c from b where c<9;
begin; with m as (update v t set a=s.c+10 from (select distinct a,c from l) s where t.x=s.a and s.c=t.a returning t.*) select * from m order by 1; rollback;
begin; with m as (update v t set a=5 from (select distinct a,c from l) s where t.a=2 and s.a=t.x returning t.*, s.*) select * from m order by 1; rollback;
begin; with m as (delete from v using (select a, max(c) m from l group by a) s where v.x=s.a and s.m=v.a returning v.*, s.*) select * from m order by 1; rollback;
begin; with m as (update w set d='q' from f where w.a=f.c and f.a between 4 and 7 returning w.*, f.*) select * from m order by 1,4; rollback;
begin; with m as (update w f set d='q' from w where w.a=f.c and f.a between 4 and 7 returning w.*, f.*) select * from m order by 1,4; rollback;
begin; with m as (update w set d='q' from (select distinct f.a, f.c from f where f.a>3) f where w.a=f.c and f.a=5 returning w.*, f.*) select * from m order by 1,4; rollback;
begin; with m as (update v t set a=s.c+10 from l left join (select distinct a, c from b) s on s.a=l.a where t.x=l.a and s.c=1 returning t.*, s.*) select * from m order by 1; rollback;
begin; with m as (update lv t set a=s.c+10 from (select distinct a,c from l) s where t.x=s.a and s.c=t.a returning t.*) select * from m order by 1; rollback;
begin; with m as (update lv b set a=1 from b s left join (select distinct a, c from l) q on q.a=s.a where b.x=s.a and q.c=b.a returning b.*, q.*) select * from m order by 1; rollback;
