-- Two sessions on one coordinator. "$MIXED other" runs statements in a second session,
-- "$MIXED behind N" does it in the background and returns when they wait for a lock on
-- shard N, "$MIXED result" waits for them and shows their output.
\set ON_ERROR_STOP off
truncate mv; insert into mv (k, v) select k, 'a' from unnest('{1,2,3,101,102,103}'::int[]) k;
\set all 'select k, v from mv order by k'
\echo what is not committed is not seen
begin; update mv set v = 'b' where k in (1, 101); insert into mv (k, v) values (4, 'b'), (104, 'b'); delete from mv where k in (3, 103);
\! $MIXED other "select k, v from mv order by k"
commit;
\! $MIXED other "select k, v from mv order by k"
\echo snapshots: REPEATABLE READ, and READ COMMITTED of the coordinator
begin isolation level repeatable read; :all;
\! $MIXED other "update mv set v = 'c' where k in (2, 102); insert into mv (k, v) values (5, 'c'), (105, 'c')"
:all; update mv set v = 'late' where k = 102; rollback;
begin isolation level repeatable read; select count(*) from mv where k < 100;
\! $MIXED other "insert into mv (k, v) values (6, 'c'), (106, 'c')"
select k from mv where k > 100 order by k; select k from mv where k < 100 order by k; commit;
begin; select count(*) from mv;
\! $MIXED other "insert into mv (k, v) values (7, 'c'), (107, 'c')"
select count(*) from mv; commit; select count(*) from mv;
\echo waiting for the other session, which commits
begin; update mv set v = v || '1' where k in (1, 101);
\! $MIXED behind 1 "update mv set v = v || '2' where k = 1 returning k, v"
commit;
\! $MIXED result
begin; update mv set v = v || '1' where k in (1, 101);
\! $MIXED behind 2 "update mv set v = v || '2' where k = 101 returning k, v"
commit;
\! $MIXED result
:all;
\echo and which rolls back
begin; delete from mv where k in (1, 101);
\! $MIXED behind 1 "delete from mv where k in (1, 101) returning k, v"
rollback;
\! $MIXED result
begin; insert into mv (k, v) values (8, 'first'), (108, 'first');
\! $MIXED behind 2 "insert into mv (k, v) values (108, 'second')"
commit;
\! $MIXED result
begin; insert into mv (k, v) values (9, 'first'), (109, 'first');
\! $MIXED behind 1 "insert into mv (k, v) values (9, 'second'), (109, 'second')"
rollback;
\! $MIXED result
:all;
\echo row locks: NOWAIT is not sent to a shard, so it waits
begin; select k from mv where k in (2, 102) order by k for update;
\! $MIXED behind 1 "select k, v from mv where k = 2 for update nowait"
update mv set v = 'locked' where k in (2, 102); commit;
\! $MIXED result
begin; update mv set v = 'gone' where k in (4, 104);
\! $MIXED behind 2 "update mv set v = 'found' where k = 104 and v = 'b' returning k"
commit;
\! $MIXED result
\echo a lock on each shard, in the opposite order: no server sees the circle, lock_timeout of the shards ends it
\if :one
alter database one set lock_timeout = '3s';
\else
alter server s1 options (add options '-c lock_timeout=3s'); alter server s2 options (add options '-c lock_timeout=8s'); -- apart, for a clock that jumps
\endif
begin; update mv set v = 'x' where k = 2;
\! $MIXED behind 1 "begin; update mv set v = 'y' where k = 102; update mv set v = 'y' where k = 2; commit"
update mv set v = 'x' where k = 102; commit;
\! $MIXED result
:all;
