-- MERGE on a partitioned table with foreign partitions: those that ON excludes do
-- not matter, and rows can be inserted into them and moved to them.
\set VERBOSITY terse
create extension postgres_fdw;
do $$ begin execute format('create server s foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for current_user server s options (user 'postgres', password_required 'false');
create table r1 (s text, v int default 5, id int, k int, z int); create table r2 (id int, k int, v int, s text, check (v < 100));
create table a (id int, k int, v int default 7, s text) partition by list (k);
create foreign table f1 (s text, v int, id int, k int) server s options (table_name 'r1'); alter table a attach partition f1 for values in (1);
create foreign table f2 partition of a for values in (2) server s options (table_name 'r2', batch_size '3');
create table l3 (v int, s text, k int, id int); alter table a attach partition l3 for values in (3); create table l4 partition of a for values in (4);
create table c (id int, k int, v int);
insert into a values (1, 3, 1, 'a'), (2, 3, 2, 'b'), (3, 4, 3, 'c'), (4, 4, 4, 'd');
insert into c values (1, 1, 10), (2, 2, 20), (3, 3, 30), (4, 4, 40), (5, 1, 50), (6, 2, 60), (7, 2, 70), (8, 4, 80), (9, 2, 90);
\echo 
begin; merge into a using c on a.id = c.id and a.k in (3, 4) when matched then update set k = c.k, v = c.v when not matched then insert values (c.id, c.k, c.v, 'n'); select tableoid::regclass, * from a order by id; rollback;
\echo 
begin; merge into a using c on a.id = c.id and a.k in (3, 4) when matched then update set k = c.k, v = c.v when not matched then insert (id, k) values (c.id, c.k) returning merge_action(), a.tableoid::regclass, a.*, c.*, old.*, new.*, new.tableoid::regclass, old.ctid; select * from r1 order by id; rollback;
begin; merge into a using c on a.id = c.id and a.k in (3, 4) when matched then update set k = c.k, v = c.v when not matched then insert (id, k) values (c.id, c.k) returning merge_action(), a.id, c.k; rollback;
begin; update a set k = 1 where k = 4 returning old.ctid, new.ctid, old.tableoid::regclass, a.tableoid::regclass, old.*, new.*; rollback;
begin; update a set k = 2 where k = 4 and id > 0 returning old.ctid, old.tableoid::regclass, a.tableoid::regclass, old.*, new.*; rollback;
begin; update a set k = 1 where k = 3 returning old.ctid, new.ctid, old.v, new.v; rollback;
\echo 
begin; with w as (merge into a using c on a.id = c.id and a.k in (3, 4) when matched and c.k = 2 then delete when matched then update set k = c.k when not matched then insert values (c.id, c.k, c.v, 'n') returning merge_action() m, a.*) select * from w order by id; select * from a order by id; rollback;
begin; merge into a using c on a.id = c.id and a.k in (3, 4) when matched then update set k = 2, v = 100 + c.v; rollback;
begin; merge into a using c on a.id = c.id and a.k in (3, 4) when not matched then insert values (c.id, 1, c.v, 'n') when matched then do nothing; table r1 order by id; rollback;
begin; merge into a using c on a.id = c.id and a.k = 3 when not matched then insert values (c.id, 9, c.v, 'n'); rollback;
\echo views
create view w1 as select id, k, v from a where k in (1, 2, 3) and v < 65 with check option;
begin; merge into w1 using c on w1.id = c.id and w1.k = 3 when matched then update set k = c.k when not matched and c.id < 7 then insert values (c.id, 1, c.v) returning merge_action(), w1.*; table r1 order by id; rollback;
begin; merge into w1 using c on w1.id = c.id and w1.k = 3 when not matched then insert values (c.id, 1, c.v) returning merge_action(), w1.*; rollback;
begin; merge into w1 using c on w1.id = c.id and w1.k = 3 when matched then update set k = 1, v = 65; rollback;
\echo triggers
create function tr() returns trigger language plpgsql as $$ begin raise notice '% % % % % % n=%', tg_name, tg_table_name, tg_when, tg_op, old, new, (select count(*) from r2); return coalesce(new, old); end $$;
create trigger t1 before insert or update or delete on l4 for each row execute function tr(); create trigger t2 after insert or update or delete on l3 for each row execute function tr();
create trigger t3 before insert on f1 for each row execute function tr(); create trigger t4 after insert on f2 for each row execute function tr();
begin; merge into a using (select * from c order by id) c on a.id = c.id and a.k in (3, 4) when matched then update set k = c.k, v = c.v when not matched then insert values (c.id, c.k, c.v, 'n'); table r2 order by id; rollback;
begin; merge into a using (select * from c order by id) c on a.id = c.id and a.k in (3, 4) when matched then update set k = 5 - a.k, v = c.v when not matched then insert values (c.id, c.k, c.v, 'n'); rollback;
drop trigger t1 on l4; drop trigger t2 on l3; drop trigger t3 on f1; drop trigger t4 on f2;
\echo 
alter foreign table f1 options (add updatable 'false');
begin; merge into a using c on a.id = c.id and a.k in (3, 4) when not matched then insert values (c.id, c.k, c.v, 'n'); rollback;
begin; merge into a using c on a.id = c.id and a.k in (3, 4) when matched then update set k = 1; rollback;
begin; merge into a using c on a.id = c.id and a.k = 4 when matched then update set k = 3 returning a.*; rollback;
alter foreign table f1 options (drop updatable);
prepare m(int) as merge into a using c on a.id = c.id and a.k = $1 when matched then update set k = c.k returning a.*, a.tableoid::regclass; 
begin; execute m(3); rollback; begin; execute m(4); rollback; execute m(1);
do $$ begin merge into a using c on a.id = c.id and a.k = 3 when matched then update set k = c.k; end $$; select tableoid::regclass, * from a order by id;
\echo which partitions
insert into a values (3, 4, 3, 'c'), (4, 4, 4, 'd');
merge into a using c on a.id = c.id when matched then update set v = 0;
merge into a using c on a.id = c.id and a.k = 3 when matched then update set v = 0 when not matched by source then delete;
merge into only a using c on a.id = c.id when matched then update set v = 0;
merge into f1 using c on f1.id = c.id when matched then delete;
merge into a using c on a.id = c.id when matched then update set nix = 0;
merge into a using c on a.nix = c.id when matched then delete;
set enable_partition_pruning = off;
merge into a using c on a.id = c.id and a.k = 3 when matched then update set v = 0;
reset enable_partition_pruning;
create view w2 as select * from a where k in (3, 4);
merge into w2 using c on w2.id = c.id + 100 when not matched by source and w2.id = 4 then delete returning w2.*;
create table i (id int, v int); create foreign table i1 (id int, v int) inherits (i) server s; insert into i values (4, 0);
merge into i using c on i.id = c.id when matched then delete;
merge into only i using c on i.id = c.id when matched then delete;
