-- What a command does with rows that it has changed itself, or that a trigger or a
-- function called by it has changed.
create schema p14; set search_path=p14;
\echo == cte upd+upd (pk, HOT)
create table t(a int primary key, b int); insert into t values(1,1);
WITH u AS (UPDATE t SET b=b+1 RETURNING b) UPDATE t SET b=b+10 RETURNING b; select * from t;
\echo == cte upd+del
truncate t; insert into t values(1,1);
WITH u AS (UPDATE t SET b=b+1 RETURNING b) DELETE FROM t RETURNING b; select * from t;
\echo == two upd ctes
truncate t; insert into t values(1,1);
WITH u AS (UPDATE t SET b=b+1 RETURNING b), v AS (UPDATE t SET b=b+100 RETURNING b) SELECT (SELECT count(*) FROM u),(SELECT count(*) FROM v); select * from t;
\echo == non-HOT, no index
create table n(a int, b int); create index n_b on n(b); insert into n values(1,1),(2,2);
WITH u AS (UPDATE n SET b=b+1 RETURNING b) UPDATE n SET b=b+10 RETURNING b; select * from n order by 1;
WITH u AS (DELETE FROM n where a=1 RETURNING b) UPDATE n SET b=b+10 RETURNING a,b; select * from n order by 1;
\echo == by key
truncate t; insert into t values(1,1),(2,2);
WITH u AS (UPDATE t SET b=b+1 WHERE a=1 RETURNING b) UPDATE t SET b=b+10 WHERE a=1 RETURNING b; select * from t order by 1;
WITH u AS (UPDATE t SET b=b+1 WHERE a=1 RETURNING b) DELETE FROM t WHERE a=1 RETURNING b; select * from t order by 1;
\echo == savepoint
begin; savepoint s; WITH u AS (UPDATE t SET b=b+1 RETURNING b) UPDATE t SET b=b+10 RETURNING b; release s; update t set b=b+1; select * from t order by 1; rollback to s; rollback;
begin; update t set b=0; savepoint s; update t set b=5; rollback to s; update t set b=b+1; select * from t order by 1; commit;
\echo == insert then delete in one tx
create table c(a int); begin; insert into c values(1); select 1; WITH d AS (DELETE FROM c RETURNING a) SELECT (select count(*) from c), (select count(*) from d); select count(*) from c; commit;
begin; insert into c values(1); savepoint s; WITH d AS (UPDATE c set a=a+1 RETURNING a) SELECT (select sum(a) from c), (select sum(a) from d); rollback to s; select * from c; commit; truncate c;
\echo == trigger updates row
create table g(a int primary key, b int);
create function g1() returns trigger language plpgsql as $$ begin update g set b=b+100 where a=old.a; if tg_op='DELETE' then return old; end if; return new; end $$;
create function g2() returns trigger language plpgsql as $$ begin update g set b=b+100 where a=old.a+1 and pg_trigger_depth()<2; if tg_op='DELETE' then return old; end if; return new; end $$;
insert into g values(1,1),(2,2),(3,3);
create trigger tr before update or delete on g for each row when (pg_trigger_depth()=0) execute function g1();
update g set b=b+1; update g set b=b+1 where a=1; delete from g; delete from g where a=1;
update g set b=b+1 from (values(1)) v(x) where v.x=g.a; delete from g using (values(1)) v(x) where v.x=g.a;
merge into g using (values(1)) v(x) on v.x=g.a when matched then update set b=0;
merge into g using (values(1)) v(x) on v.x=g.a when matched then delete;
insert into g values(1,5) on conflict(a) do update set b=excluded.b;
select * from g order by 1; drop trigger tr on g;
\echo == trigger updates next row
create trigger tr before update or delete on g for each row when (pg_trigger_depth()=0) execute function g2();
update g set b=b+1; delete from g; update g set b=b+1 where a in (1,2); 
update g set b=b+1 from (values(1),(2)) v(x) where v.x=g.a; delete from g using (values(1),(2)) v(x) where v.x=g.a;
merge into g using (values(1),(2)) v(x) on v.x=g.a when matched then update set b=0;
insert into g values(1,5),(2,6) on conflict(a) do update set b=excluded.b;
select * from g order by 1; drop trigger tr on g;
\echo == trigger deletes row
create function g3() returns trigger language plpgsql as $$ begin delete from g where a=old.a; return coalesce(new,old); end $$;
create trigger tr before update or delete on g for each row when (pg_trigger_depth()=0) execute function g3();
update g set b=b+1; delete from g; merge into g using (values(1)) v(x) on v.x=g.a when matched then delete;
insert into g values(1,5) on conflict(a) do update set b=excluded.b;
select * from g order by 1; drop trigger tr on g;
\echo == volatile function in query
create function vf(k int) returns int language plpgsql volatile as $$ begin update g set b=b+1000 where a=k; return 1; end $$;
update g set b=vf(a); delete from g where vf(a)=1; update g set b=vf(a) where a=1; delete from g where a=1 and vf(a)=1;
update g set b=vf(a+1); update g set b = b+vf(3) where a<3; select * from g order by 1;
merge into g using (values(1)) v(x) on v.x=g.a when matched then update set b=vf(1);
insert into g values(1,5) on conflict(a) do update set b=vf(1);
select * from g order by 1;
\echo == merge twice
merge into g using (values(1),(1)) v(x) on v.x=g.a when matched then update set b=0;
merge into g using (values(1),(1)) v(x) on v.x=g.a when matched then delete;
merge into g using (values(1),(1)) v(x) on v.x=g.a when matched then do nothing;
insert into g values(9,1),(9,2) on conflict(a) do update set b=excluded.b;
with u as (update g set b=b+1 returning a) merge into g using (values(1)) v(x) on v.x=g.a when matched then update set b=0;
with u as (update g set b=b+1 returning a) merge into g using (values(1)) v(x) on v.x=g.a when matched then delete;
with u as (delete from g returning a) merge into g using (values(1)) v(x) on v.x=g.a when matched then update set b=7 when not matched then insert values(1,8);
with u as (update g set b=b+1 returning a) insert into g values(1,5) on conflict(a) do update set b=excluded.b+50;
select * from g order by 1;
\echo == self fk
create table f(a int primary key, p int references f);
insert into f values(1,1); insert into f values(2,3),(3,2); insert into f values(4,5); insert into f values(6,6),(7,99);
update f set p=a; update f set a=a+10,p=p+10; update f set p=77 where a=11; select * from f order by 1;
insert into f select 30,31 union all select 31,30; delete from f where a in (30,31); delete from f where a=11; select * from f order by 1;
insert into f values(1,2) on conflict(a) do nothing; insert into f values(12,2) on conflict(a) do update set p=1234;
merge into f using (values(40,41)) v(x,y) on f.a=v.x when not matched then insert values(x,y);
merge into f using (values(12,41)) v(x,y) on f.a=v.x when matched then update set p=y;
update f set p=v.y from (values(12,41)) v(x,y) where f.a=v.x;
select * from f order by 1;
create table pa(a int primary key); create table ch(a int references pa); insert into pa values(1); insert into ch values(1);
merge into pa using (values(1)) v(x) on v.x=pa.a when matched then delete; merge into pa using (values(1)) v(x) on v.x=pa.a when matched then update set a=5;
update pa set a=6; insert into pa values(1) on conflict (a) do update set a=9; copy ch from stdin;
3
\.
select * from pa; select * from ch;
\echo == trigger order with fk
create function lg() returns trigger language plpgsql as $$ begin raise notice '% % %', tg_name, tg_op, new; return null; end $$;
create trigger "A" after insert or update on ch for each row execute function lg(); create trigger z after insert or update on ch for each row execute function lg();
insert into ch values(1),(2); insert into ch values(1); update ch set a=8;
\echo == from: several join rows
create table r(a int primary key,b int); insert into r values(1,0),(2,0); create table us(a int,b int); insert into us values(1,5),(1,6),(2,7);
update r set b=us.b from us where us.a=r.a returning r.*, us.*; delete from r using us where us.a=r.a returning r.*,us.*;
\echo == partitions
create table p(a int,b int) partition by list(a); create table p1 partition of p for values in(1); create table p2 partition of p for values in(2);
insert into p values(1,1),(2,2);
with u as (update p set a=3-a returning a,b) update p set b=b+10 returning a,b; select tableoid::regclass,* from p order by b;
with u as (update p set a=3-a returning a,b) delete from p returning a,b; select tableoid::regclass,* from p order by b;
begin; update p set a=3-a; update p set a=3-a; select tableoid::regclass,* from p order by b; commit;
update p set a=3-p.a from (values(1),(2)) v(x) where v.x=p.b; select tableoid::regclass,* from p order by b;
