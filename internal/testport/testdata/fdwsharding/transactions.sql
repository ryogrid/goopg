-- Scenarios of TestPort_PostgresFdwShardingTransactions. f1, f2 and f3 are the
-- partitions of d (LIST (s)), each on a shard of its own, in the order of the
-- remote COMMITs; shard{1} is the server of f1. On the shards k is unique,
-- checked at COMMIT. A line is SQL for the coordinator or
--   \b SQL          for a second session of the coordinator
--   \shard N SQL    directly on a shard
--   \cut N TEXT     the connection breaks instead of passing on a statement that begins with TEXT
--   \lose N TEXT    the statement is passed on, and the connection breaks instead of the reply
--   \cancel N SQL   SQL for the coordinator, cancelled when it sleeps on the shard
--   \break N        all connections to the shard break now

== commit on all shards
BEGIN;
INSERT INTO f1 VALUES (1, 1);
INSERT INTO f2 VALUES (2, 1);
INSERT INTO f3 VALUES (3, 1);
INSERT INTO local VALUES (1);
COMMIT;

== order does not depend on first use
BEGIN;
INSERT INTO f3 VALUES (3, 1);
INSERT INTO f1 VALUES (1, 1);
INSERT INTO f2 VALUES (2, 1);
COMMIT;

== rollback on all shards
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
INSERT INTO local VALUES (1);
ROLLBACK;

== a statement that fails on one shard
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1), (2, -1);

== the first COMMIT fails
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1), (1, 1);
INSERT INTO local VALUES (1);
COMMIT;
SELECT count(*) FROM d;

== the second COMMIT fails
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1), (2, 1);
INSERT INTO local VALUES (1);
COMMIT;
SELECT count(*) FROM d;

== the last COMMIT fails
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1), (3, 1);
INSERT INTO local VALUES (1);
COMMIT;
SELECT count(*) FROM d;

== two COMMITs fail
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1), (2, 1), (3, 1);
COMMIT;
SELECT count(*) FROM d;

== COMMIT fails without a transaction block
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1), (2, 1);

== a deferred constraint of a local table fails
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
INSERT INTO local VALUES (1), (1);
COMMIT;

== the local COMMIT fails after the remote ones
BEGIN ISOLATION LEVEL SERIALIZABLE;
SELECT count(*) FROM ser1;
\b BEGIN ISOLATION LEVEL SERIALIZABLE;
\b SELECT count(*) FROM ser2;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
INSERT INTO ser2 VALUES (1);
\b INSERT INTO ser1 VALUES (1);
\b COMMIT;
COMMIT;
SELECT count(*) FROM d;

== a shard is lost at the first COMMIT
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
\cut 1 COMMIT
COMMIT;
SELECT count(*) FROM d;

== a shard is lost at the second COMMIT
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
\cut 2 COMMIT
COMMIT;
SELECT count(*) FROM d;

== a shard is lost after the second COMMIT, before its reply
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
\lose 2 COMMIT
COMMIT;
SELECT count(*) FROM d;

== a shard is lost before COMMIT
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
\break 2
COMMIT;
SELECT count(*) FROM d;

== a shard is lost in a statement
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1);
\cut 3 DECLARE
SELECT count(*) FROM f3;
SELECT 1;
COMMIT;
SELECT count(*) FROM d;

== an idle connection is lost between transactions
SELECT count(*) FROM d;
\break 2
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);

== the connection breaks again when it starts
SELECT count(*) FROM d;
\cut 2 START
SELECT count(*) FROM d;

== the connection breaks at the ABORT
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
\cut 2 ABORT
ROLLBACK;
SELECT count(*) FROM d;

== no connection can be made
\break 2
\shard 2 SELECT 1
ALTER SERVER shard{2} OPTIONS (SET port '1');
BEGIN;
INSERT INTO f1 VALUES (1, 1);
INSERT INTO f2 VALUES (2, 1);
COMMIT;
ALTER SERVER shard{2} OPTIONS (SET port 'PORT{2}');
SELECT count(*) FROM d;

== savepoints
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
SAVEPOINT a;
INSERT INTO f1 VALUES (1, 2);
SAVEPOINT b;
INSERT INTO f2 VALUES (2, 3);
ROLLBACK TO b;
INSERT INTO f3 VALUES (3, 4);
RELEASE a;
COMMIT;

== a shard is used first in a savepoint
BEGIN;
SAVEPOINT a;
SAVEPOINT b;
INSERT INTO f2 VALUES (2, 1);
ROLLBACK TO a;
INSERT INTO f1 VALUES (1, 1);
COMMIT;

== an error in a savepoint
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
SAVEPOINT a;
INSERT INTO d VALUES (1, 2), (2, 2), (3, 2), (2, -1);
ROLLBACK TO a;
INSERT INTO d VALUES (1, 3), (2, 3), (3, 3);
COMMIT;

== a shard is lost in a savepoint, then used
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
SAVEPOINT a;
\break 2
INSERT INTO f2 VALUES (2, 2);
ROLLBACK TO a;
INSERT INTO f1 VALUES (1, 3);
INSERT INTO f2 VALUES (2, 3);
ROLLBACK TO a;
COMMIT;
SELECT count(*) FROM d;

== a shard is lost in a savepoint, then COMMIT
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
SAVEPOINT a;
\break 2
SELECT count(*) FROM f2;
ROLLBACK TO a;
INSERT INTO f1 VALUES (1, 3);
COMMIT;
SELECT count(*) FROM d;

== a shard is lost at ROLLBACK TO
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
SAVEPOINT a;
INSERT INTO d VALUES (1, 2), (2, 2), (3, 2);
\cut 2 ROLLBACK
ROLLBACK TO a;
INSERT INTO f1 VALUES (1, 3);
COMMIT;
SELECT count(*) FROM d;

== a shard is lost at RELEASE
BEGIN;
SAVEPOINT a;
INSERT INTO d VALUES (1, 2), (2, 2), (3, 2);
\cut 2 RELEASE
RELEASE a;
ROLLBACK TO a;
COMMIT;
SELECT count(*) FROM d;

== a statement is cancelled
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
SAVEPOINT a;
\cancel 2 SELECT * FROM slow2;
ROLLBACK TO a;
SELECT count(*) FROM d;
COMMIT;

== a statement is cancelled and the transaction ends
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
\cancel 2 SELECT * FROM slow2;
COMMIT;
SELECT count(*) FROM d;

== prepared statements go away after an error
BEGIN;
SAVEPOINT a;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1), (2, -1);
ROLLBACK TO a;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
COMMIT;

== PREPARE TRANSACTION
BEGIN;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
PREPARE TRANSACTION 'x';
SELECT count(*) FROM d;

== a snapshot for each shard, taken at its first use
BEGIN;
SELECT count(*) FROM f1;
\shard 1 INSERT INTO t VALUES (1, 1)
\shard 2 INSERT INTO t VALUES (2, 1)
SELECT s, count(*) FROM d GROUP BY s;
COMMIT;
SELECT count(*) FROM d;

== REPEATABLE READ is no snapshot over the shards
BEGIN ISOLATION LEVEL REPEATABLE READ;
SELECT count(*) FROM local;
\shard 1 INSERT INTO t VALUES (1, 1)
SELECT count(*) FROM f1;
\shard 1 INSERT INTO t VALUES (1, 2)
SELECT count(*) FROM f1;
COMMIT;

== a row changed by another transaction
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
BEGIN;
SELECT count(*) FROM d;
\shard 2 UPDATE t SET k = 5
UPDATE d SET k = 6;
COMMIT;
SELECT s = 2 AS second, k FROM d ORDER BY 1, 2;

== a row changed by another transaction of the coordinator
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
BEGIN;
SELECT count(*) FROM d;
\b UPDATE d SET k = 5;
UPDATE d SET k = k + 1 WHERE k = 1 AND random() >= 0;
ROLLBACK;

== SERIALIZABLE on the shards
\shard 2 INSERT INTO t VALUES (2, 1)
BEGIN ISOLATION LEVEL SERIALIZABLE;
SELECT count(*) FROM d;
\b BEGIN ISOLATION LEVEL SERIALIZABLE;
\b SELECT count(*) FROM d;
INSERT INTO f2 VALUES (2, 2);
\b INSERT INTO f2 VALUES (2, 3);
\b COMMIT;
COMMIT;
SELECT count(*) FROM d;

== READ ONLY
BEGIN READ ONLY;
SELECT count(*) FROM d;
INSERT INTO d VALUES (1, 1);
COMMIT;

== keep_connections off
ALTER SERVER shard{2} OPTIONS (ADD keep_connections 'off');
SELECT count(*) FROM d;
INSERT INTO d VALUES (1, 1), (2, 1), (3, 1);
SELECT count(*) FROM postgres_fdw_get_connections();
ALTER SERVER shard{2} OPTIONS (DROP keep_connections);
