-- ROLLBACK TO releases the relation locks of the subtransaction
create table q1 (a int);
-- statements for prepared transactions in a failed block, and wrong names
begin; select 1/0; commit prepared 'x'; rollback prepared 'x'; prepare transaction 'x'; 
select 1;
begin; commit prepared 'x'; commit;
begin; savepoint s; lock q1 in share mode; select mode from pg_locks where relation = 'q1'::regclass; rollback to s; select mode from pg_locks where relation = 'q1'::regclass; lock q1 in access share mode; savepoint s2; lock q1 in access share mode; lock q1; rollback to s2; select mode from pg_locks where relation = 'q1'::regclass; commit;
begin; savepoint s; lock q1 in share mode; release s; select mode from pg_locks where relation = 'q1'::regclass; savepoint s; rollback to s; select mode from pg_locks where relation = 'q1'::regclass; commit;
begin; savepoint s; insert into q1 values (1); rollback to s; select mode from pg_locks where relation = 'q1'::regclass; commit;
prepare transaction ''; 
begin; prepare transaction ''; 
rollback prepared '';
begin; insert into q1 values (3); prepare transaction 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa';
create function q1f() returns int language plpgsql as $$
begin
  begin
    lock q1 in share mode;
    raise division_by_zero;
  exception when division_by_zero then
    return (select count(*) from pg_locks where relation = 'q1'::regclass);
  end;
end $$;
begin; select q1f(); lock q1 in access share mode; select q1f(); commit;
drop function q1f();
drop table q1;
