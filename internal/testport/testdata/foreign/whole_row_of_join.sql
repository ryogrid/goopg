-- P18-115: rows of tables as values of a pushed join, below a projection
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN EXECUTE format('CREATE SERVER lo FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); END $$;
CREATE USER MAPPING FOR CURRENT_USER SERVER lo OPTIONS (user 'postgres', password_required 'false');
create table r0 (a int, b int, c text); insert into r0 select i, i%6, 'x'||i%4 from generate_series(1,8) i; create table rs (a int not null, d int); insert into rs select i, i%4 from generate_series(1,8) i; create table l (a int, z int); insert into l select i,i from generate_series(1,8) i; analyze r0; analyze rs; analyze l;
create foreign table t0 (a int, b int, c text) server lo options (table_name 'r0', use_remote_estimate 'true'); create foreign table s1 (a int not null, d int) server lo options (table_name 'rs', use_remote_estimate 'true');
-- 1
select s from t0 t join s1 s on t.a=s.a and t.b>0 order by t.b+random()*0, t.a;
-- 2
select s, l.z from (t0 t join s1 s on t.a=s.a and t.b>0) join l on l.a=t.a order by l.z;
-- 3
select s, l.z from (t0 t join s1 s on t.a=s.a and t.b>0) left join l on l.a=t.b order by l.z, t.a;
-- 4
select l.z, x.s from l left join lateral (select s, t.b from t0 t join s1 s on t.a=s.a and t.b>0 offset 0) x on x.b=l.a order by 1,2;
-- 5
with m as materialized (select s, t.b from t0 t join s1 s on t.a=s.a and t.b>0) select m.s, l.z from m join l on l.a=m.b order by 2,1;
-- 6
select max(s::text), array_agg(s order by s.d+0, s.a) from t0 t join s1 s on t.a=s.a and t.b>0 group by t.b order by 1;
-- 7
select s, row_number() over (order by t.a) from t0 t join s1 s on t.a=s.a and t.b>0;
-- 8
insert into l select (s).a+100, (s).d from (select s from t0 t join s1 s on t.a=s.a and t.b>0 offset 0) q returning *;
-- 9
update l set z=-1 from t0 t join s1 s on t.a=s.a and t.b>0 where l.a=t.a returning l.*, s;
-- 10
delete from l using t0 t join s1 s on t.a=s.a and t.b>0 where l.a=t.a returning l.*, s, t;
-- 12
create view v as select * from t0 where b>0 and b<4 with check option; with m as (update v t set c='q' from s1 s where t.a=s.a returning s) select * from m;
-- 13
update v t set c='q' from s1 s where t.a=s.a returning s;
-- 14
create function lf(int) returns int language plpgsql as 'begin return $1; end'; update t0 t set c='q' from s1 s where t.a=s.a and lf(t.b)>0 returning s; delete from t0 t using s1 s where t.a=s.a and lf(t.b)>1 returning s, t;
-- 15
create trigger tr after insert or update or delete on t0 for each row execute function suppress_redundant_updates_trigger(); drop trigger tr on t0; create function tf() returns trigger language plpgsql as 'begin return null; end'; create trigger tr after update or delete on t0 for each row execute function tf(); update t0 t set b=3 from s1 s where t.a=s.a returning s; delete from t0 t using s1 s where t.a=s.a returning s;
