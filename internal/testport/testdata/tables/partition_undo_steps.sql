-- Partitions made, attached, detached and dropped in one transaction, undone at every step.
create table r (k int, v text, constraint ck check (k < 1000)) partition by range (k);
create table r1 partition of r for values from (0) to (10); create table r2 partition of r for values from (10) to (20) partition by list (k);
create table r2a partition of r2 for values in (10, 11); create table r2b partition of r2 default; create index ri on r (k); alter table r add constraint ru unique (k);
insert into r values (1), (2), (10), (15);
\set show 'select tableoid::regclass, k from r order by 2; select inhparent::regclass, inhrelid::regclass from pg_inherits order by 1, 2; select conrelid::regclass, conname from pg_constraint where conrelid::regclass::text ~ ''^r'' order by 1, 2; select indexrelid::regclass, indisvalid from pg_index where indrelid::regclass::text ~ ''^r'' order by 1;'
-- parent dropped
begin; create table r3 partition of r for values from (20) to (30); drop table r; create table r (z int); rollback; :show
insert into r values (3), (11), (16); 
-- sub-partitioned dropped
begin; create table r3 partition of r for values from (20) to (30); drop table r2; rollback; :show
begin; create table r2c partition of r2 for values in (12); drop table r2; rollback; :show
insert into r values (12);
-- attach and detach
begin; create table n (k int, v text, constraint ck check (k < 1000)); alter table r attach partition n for values from (30) to (40); alter table r detach partition r1; rollback; :show
begin; alter table r detach partition r1; create table n (k int, v text, constraint ck check (k < 1000)); alter table r attach partition n for values from (0) to (10); insert into r values (7); rollback; :show
create table n (k int, v text, constraint ck check (k < 1000));
begin; alter table r attach partition n for values from (30) to (40); alter table r detach partition n; alter table r detach partition r2; alter table r attach partition r2 for values from (10) to (25); rollback; :show
-- savepoints after each step
begin; savepoint a; create table r3 partition of r for values from (20) to (30); savepoint b; alter table r detach partition r1; savepoint c; drop table r2; savepoint d; alter table r attach partition n for values from (30) to (40); savepoint e; drop table r3;
rollback to e; :show
rollback to d; :show
rollback to c; :show
rollback to b; :show
rollback to a; :show
commit; :show
-- an error
begin; create table r3 partition of r for values from (20) to (30); alter table r detach partition r1; select 1/0; commit; :show
begin; create table r3 partition of r for values from (20) to (30); drop table r1; create table r3 (a int); commit; :show
insert into r values (4), (13); select * from r where k = 4; explain (costs off) select * from r where k = 4; insert into r values (4);
