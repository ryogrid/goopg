-- SET SESSION CHARACTERISTICS sets the defaults of the transactions to come (JDBC: setReadOnly, setTransactionIsolation)
create table sc (a int);
set session characteristics as transaction isolation level repeatable read, read only, deferrable;
show default_transaction_isolation;
show default_transaction_read_only;
show default_transaction_deferrable;
show transaction_isolation;
show transaction_read_only;
insert into sc values (1);
begin;
show transaction_isolation;
show transaction_deferrable;
insert into sc values (1);
rollback;
begin isolation level read committed read write;
show transaction_isolation;
insert into sc values (1);
commit;
set session characteristics as transaction read write not deferrable isolation level read committed;
insert into sc values (2);

-- not the transaction that is open
begin;
set session characteristics as transaction isolation level serializable read only;
show transaction_isolation;
show transaction_read_only;
show default_transaction_isolation;
insert into sc values (3);
rollback;
show default_transaction_isolation;
show default_transaction_read_only;

-- LOCAL
begin;
set local session characteristics as transaction isolation level serializable;
show default_transaction_isolation;
commit;
show default_transaction_isolation;
set local session characteristics as transaction read only;
show default_transaction_read_only;

-- the last mode counts
set session characteristics as transaction read only, read write;
show default_transaction_read_only;
set session session characteristics as transaction isolation level read uncommitted;
show default_transaction_isolation;
reset default_transaction_isolation;
show default_transaction_isolation;

-- in one message, and in a function
set session characteristics as transaction read only\; show transaction_read_only;
set session characteristics as transaction read write;
do $$ begin set session characteristics as transaction isolation level serializable; end $$;
show default_transaction_isolation;
reset all;

set characteristics as transaction read only;
set local characteristics as transaction read only;
set session characteristics as transaction;
set session characteristics as transaction isolation level snapshot;
set session characteristics transaction read only;
set session characteristics = 1;
set characteristics = 1;
set session characteristics.a = 1;
show characteristics.a;
set default_transaction_read_only = on\; insert into sc values (4)\; show transaction_read_only;
insert into sc values (5);
set default_transaction_read_only = off;

-- SET SESSION name is SET name
set session work_mem = '1MB';
show work_mem;
set session work_mem to default;
set session foo.a = 1;
show foo.a;
set session time zone 'UTC';
show timezone;
set session = 1;
set session session = 1;
set session search_path to public, pg_catalog;
show search_path;
set session role none;
set session nothing = 1;
set session nothing;
select * from sc order by a;
drop table sc;
