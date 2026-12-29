-- Modes, keyspaces and prepared transactions of advisory locks
create temp view a as select classid, objid, objsubid, mode, granted, pid is null as prepared
  from pg_locks where locktype = 'advisory' and classid = 77 order by 1, 2, 3, 4, 6;
-- 77 << 32 = 330712481792
begin;
select pg_advisory_xact_lock_shared(330712481793);
select pg_advisory_xact_lock_shared(77, 1);
select pg_advisory_xact_lock(330712481794);
table a;
rollback;
begin;
select pg_advisory_xact_lock_shared(330712481793);
select pg_advisory_xact_lock_shared(77, 1);
select pg_advisory_xact_lock(330712481794);
prepare transaction 'adv1';
table a;
select pg_try_advisory_lock_shared(330712481793);
select pg_try_advisory_lock(330712481793);
select pg_try_advisory_lock(77, 1);
select pg_try_advisory_lock(77, 2);
select pg_try_advisory_lock_shared(330712481794);
table a;
-- the mode counts at unlock
select pg_advisory_unlock(330712481793);
select pg_advisory_unlock_shared(330712481793);
select pg_advisory_unlock_shared(330712481793);
select pg_advisory_unlock_shared(77, 2);
select pg_advisory_unlock(77, 2);
select pg_advisory_unlock_shared(330712481794);
-- a wait ends with an error
set lock_timeout = '50ms';
select pg_advisory_lock(330712481793);
select pg_advisory_lock_shared(330712481794);
reset lock_timeout;
set statement_timeout = '50ms';
select pg_advisory_lock(330712481793);
reset statement_timeout;
table a;
commit prepared 'adv1';
table a;
-- both modes
select pg_advisory_lock_shared(77, 3), pg_advisory_lock(77, 3), pg_advisory_lock(77, 3);
table a;
select pg_advisory_unlock(77, 3), pg_advisory_unlock(77, 3), pg_advisory_unlock(77, 3);
table a;
begin;
select pg_advisory_xact_lock(77, 3);
prepare transaction 'adv2';
select pg_advisory_unlock_shared(77, 3);
begin;
select pg_advisory_lock(77, 4);
select pg_advisory_xact_lock(77, 5);
prepare transaction 'adv2';
table a;
select pg_try_advisory_lock(77, 5);
rollback prepared 'adv2';
select pg_try_advisory_lock(77, 5);
select pg_advisory_unlock_all();
table a;
select pg_advisory_lock(null), pg_try_advisory_lock(1, null), pg_advisory_unlock(null);
-- savepoints
begin;
select pg_advisory_xact_lock(77, 6);
savepoint s;
select pg_advisory_xact_lock(77, 6), pg_advisory_xact_lock(77, 7), pg_advisory_lock(77, 8);
rollback to s;
table a;
commit;
table a;
select pg_advisory_unlock_all();
-- NOWAIT names the relation
create table adv_t (a int);
begin;
lock adv_t in share mode;
prepare transaction 'adv3';
begin;
lock table adv_t nowait;
rollback;
begin;
lock table public.adv_t in row exclusive mode nowait;
rollback;
commit prepared 'adv3';
drop table adv_t;
