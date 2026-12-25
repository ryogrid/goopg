-- CheckTableNotInUse
create table t (a int); insert into t values (1), (2); create index ti on t (a);
create table u (a int) partition by list (a); create table u1 partition of u for values in (1); create table u2 partition of u for values in (2); insert into u values (1), (2);
begin; declare c cursor for select * from t; fetch c; truncate t; rollback;
begin; declare c cursor for select * from t; truncate t; rollback;
begin; declare c cursor for select * from t; fetch all c; truncate t; rollback;
begin; declare c cursor for select * from t; fetch c; drop table t; rollback;
begin; declare c cursor for select * from t; fetch c; alter table t add b int; rollback;
begin; declare c cursor for select * from t; fetch c; alter table t owner to postgres; rollback;
begin; declare c cursor for select * from t; fetch c; create index on t (a); rollback;
begin; declare c cursor for select * from t; fetch c; cluster t using ti; rollback;
cluster t;
begin; declare c cursor for select * from t; fetch c; lock table t; alter table t rename a to b; alter table t rename to tt; rollback;
begin; declare c cursor for select * from t; fetch c; close c; truncate t; rollback;
begin; declare c cursor with hold for select * from t; fetch c; commit; truncate t; fetch c; close c;
insert into t values (1), (2);
begin; declare c cursor for select * from t; savepoint s; truncate t; rollback to s; fetch c; rollback;
begin; savepoint s; declare c cursor for select * from t; rollback to s; truncate t; rollback;
-- an index is in use where the plan scans it, or the table is written
set enable_seqscan = off; set enable_bitmapscan = off;
begin; declare c cursor for select * from t where a = 1; fetch c; drop index ti; rollback;
begin; declare c cursor for select * from t where a = 1; fetch c; reindex index ti; rollback;
reset enable_seqscan; reset enable_bitmapscan;
begin; declare c cursor for select * from t where a + 1 = 2; fetch c; drop index ti; rollback;
-- partitions
begin; declare c cursor for select * from u; fetch c; truncate u; rollback;
begin; declare c cursor for select * from u; fetch c; alter table u add b int; rollback;
begin; declare c cursor for select * from u; fetch c; drop table u2; rollback;
begin; declare c cursor for select * from u; fetch c; drop table u; rollback;
begin; declare c cursor for select * from u where a = 1; fetch c; drop table u2; rollback;
-- the statement around a function
create function f() returns int language plpgsql as $$ begin truncate t; return 1; end $$;
select f() from t;
select f() from t \bind \g
insert into t select 1 where f() = 1;
do $$ declare r record; begin for r in select * from t loop truncate t; end loop; end $$;
do $$ declare r record; begin for r in select * from t loop alter table t add z int; end loop; end $$;
create function g() returns trigger language plpgsql as $$ begin execute tg_argv[0]; return null; end $$;
create trigger x after insert on t for each row execute function g('truncate t');
insert into t values (3);
drop trigger x on t;
create trigger x after insert on t for each statement execute function g('drop index ti');
insert into t values (3);
drop trigger x on t;
create materialized view m as select * from t;
begin; declare c cursor for select * from m; fetch c; refresh materialized view m; rollback;
select f();
select count(*) from t;
-- pending trigger events
create table p (a int primary key); create table c (a int references p deferrable initially deferred, b int); insert into p values (1), (2);
begin; insert into c values (1); alter table c add x int; rollback;
begin; insert into c values (1); truncate c; rollback;
begin; insert into c values (1); truncate c, p; rollback;
begin; insert into c values (1); drop table c; rollback;
begin; insert into c values (1); create index on c (b); rollback;
begin; insert into c values (1); alter table p add x int; rollback;
begin; insert into c values (1); set constraints all immediate; alter table c add x int; rollback;
begin; insert into c values (1); alter table c rename b to bb; rollback;
insert into c values (1);
begin; delete from p where a = 1; alter table p add x int; rollback;
begin; update c set b = 1; alter table c add x int; rollback;
begin; update c set a = 2; alter table c add x int; rollback;
create function tf() returns trigger language plpgsql as $$ begin return null; end $$;
create table r (a int unique deferrable initially deferred); create constraint trigger ct after insert on r deferrable initially deferred for each row execute function tf();
begin; insert into r values (1); alter table r add x int; rollback;
begin; savepoint s; insert into r values (1); rollback to s; alter table r add x int; rollback;
begin; insert into r values (1); create trigger y before insert on r for each row execute function tf(); rollback;
