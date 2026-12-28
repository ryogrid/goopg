create table c1 (a int);
set default_transaction_read_only = on;
\set show 'select current_setting(\'transaction_isolation\'), current_setting(\'transaction_read_only\') ro, current_setting(\'transaction_deferrable\') d;'
start transaction isolation level repeatable read, read write, deferrable;
insert into c1 values (1);
select 1/0;
commit and chain;
:show
commit;
start transaction isolation level serializable, read write, not deferrable;
savepoint x;
select 1/0;
rollback and chain;
:show
commit;
start transaction isolation level serializable, read write;
savepoint x; release x;
select 1/0;
rollback and chain;
:show
commit;
start transaction isolation level serializable, read write;
select 1/0; commit and chain; 
:show
commit;
start transaction isolation level serializable, read write\; select 1/0;
commit and chain; 
:show
commit;
start transaction isolation level repeatable read, read write, deferrable;
syntax;
commit and chain;
:show
commit;
start transaction isolation level repeatable read, read write, deferrable;
insert into c1 values (1);
insert into c1 values (1/0);
rollback and chain;
:show
commit;
reset default_transaction_read_only;
begin; savepoint x; set transaction read only; :show rollback to x; :show release x; :show commit;
begin; savepoint x; set transaction read only; release x; :show commit;
begin; set transaction read only; savepoint x; set transaction read only; savepoint y; release y; :show rollback to x; :show commit;
begin; savepoint x; set local transaction_read_only = on; :show rollback to x; :show insert into c1 values (2); commit;
begin; savepoint a; savepoint b; set transaction read only; release b; :show release a; :show commit;
create function cf() returns text language plpgsql as $$ begin begin perform set_config('transaction_read_only', 'on', true); raise division_by_zero; exception when division_by_zero then return current_setting('transaction_read_only'); end; end $$;
begin; select cf(); :show commit;
drop function cf(); drop table c1;

-- the modes of a second BEGIN count, after a warning
begin; begin; commit;
begin; start transaction isolation level serializable; show transaction_isolation; commit;
begin; begin read only; show transaction_read_only; commit;
begin; select 1; start transaction isolation level serializable; commit;
begin\; begin\; select 1\; commit;
begin; select 1; begin; commit;
begin;
select 1;
start transaction isolation level serializable;
commit;
begin; start transaction read write read only; show transaction_read_only; begin read write; commit;

-- NOT DEFERRABLE against the default; START TRANSACTION has a command tag of its own
set default_transaction_deferrable = on;
begin not deferrable; show transaction_deferrable; commit;
begin; show transaction_deferrable; commit;
start transaction not deferrable, deferrable; show transaction_deferrable; commit;
begin deferrable, not deferrable; show transaction_deferrable; commit;
start transaction read only; start transaction; commit;
reset default_transaction_deferrable;

-- a function cannot set them
create function xf1() returns int language sql set transaction_read_only = on as 'select 1';
create function xf1() returns int language sql set transaction_isolation = 'serializable' as 'select 1';
create function xf1() returns int language sql as 'select 1';
alter function xf1() set transaction_deferrable = on;
alter function xf1() reset transaction_read_only;
select xf1(), proconfig from pg_proc where proname = 'xf1';
drop function xf1();
