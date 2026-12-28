-- CREATE and DROP SUBSCRIPTION with a slot do not run in a transaction block
begin; create subscription s1 connection 'dbname=nosuch' publication p; rollback;
create table t(a int)\; create subscription s1 connection 'dbname=nosuch' publication p;
do $$ begin create subscription s1 connection 'dbname=nosuch' publication p; end $$;
begin; create subscription s1 connection 'dbname=nosuch' publication p with (create_slot = false, connect = false, slot_name = none, enabled = false); drop subscription s1; rollback;
begin; create subscription s1 connection 'dbname=nosuch' publication p with (connect = false); rollback;
create subscription s1 connection 'dbname=nosuch' publication p with (connect = false);
begin; drop subscription s1; rollback;
alter subscription s1 set (slot_name = none); drop subscription s1;
drop table if exists t;
