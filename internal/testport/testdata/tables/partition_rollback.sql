-- A transaction that adds a partition and takes another one away is rolled back:
-- the one it took away is a partition again, with its rows.
create table r (k int) partition by range (k); create table r1 partition of r for values from (0) to (10); create table r2 partition of r for values from (10) to (20); create table r0 partition of r for values from (-10) to (0); insert into r values (3), (-3), (13);
begin; create table r3 partition of r for values from (20) to (30); alter table r detach partition r1; drop table r2; create table r1b partition of r for values from (0) to (10); insert into r values (25), (5); savepoint a; alter table r detach partition r3; drop table r0; select tableoid::regclass, * from r order by 2; rollback to a; select tableoid::regclass, * from r order by 2; rollback;
select tableoid::regclass, * from r order by 2;
begin; create table r3 (k int); alter table r attach partition r3 for values from (20) to (30); drop table r2; rollback; select tableoid::regclass, * from r order by 2;
begin; create table r3 partition of r for values from (20) to (30); alter table r detach partition r1; commit; select tableoid::regclass, * from r order by 2; select inhrelid::regclass from pg_inherits where inhparent = 'r'::regclass order by 1;
create table i (a int); create table i1 () inherits (i); create table i2 () inherits (i); insert into i1 values (1); insert into i2 values (2);
begin; create table i3 () inherits (i); alter table i1 no inherit i; drop table i2; rollback; select tableoid::regclass, * from i order by 2;
do $$ begin create table r4 partition of r for values from (40) to (50); drop table r2; raise exception 'x'; exception when others then null; end $$; select tableoid::regclass, * from r order by 2; insert into r values (14);
