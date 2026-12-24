# 16 — Sharding with foreign partitions

- Status: proposed
- Date: 2026-12-24

The goal of the owner: a table is divided over several servers with declarative partitioning, its partitions are foreign tables of
`postgres_fdw`, and the planner uses the placement. The measure is the original: PostgreSQL 18.3 as the coordinator. What the original
cannot do is a limit here too (section 6). Tasks S-1 to S-10 are in `TODO-PFDW.md`; the parts that exist or are designed elsewhere are in
[05](05-planner.md), [06](06-executor-and-dml.md), [12](12-planner-joins-and-upper.md) and [13](13-planner-partitions-and-appends.md).

Every statement about PostgreSQL below was read in the sources (paths under `postgres/`) and seen in a plan of 18.3; the plans are those of
`internal/testport/testdata/fdwsharding/steps.sql`.

## 1. The setup

```sql
CREATE TABLE orders (oid int, cust int, region text, d date, amount numeric) PARTITION BY HASH (oid);
CREATE TABLE items  (oid int, line int, sku int, qty int, price numeric)     PARTITION BY HASH (oid);
CREATE FOREIGN TABLE orders_1 PARTITION OF orders FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'orders');
CREATE FOREIGN TABLE items_1  PARTITION OF items  FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'items');
-- and so on for s2 and s3
SET enable_partitionwise_join = on;       -- both are off by default
SET enable_partitionwise_aggregate = on;
```

- **Placement is the coordinator's.** It computes the partition of a row; a shard knows nothing about bounds and accepts any row that is written
  to it directly. A row on the wrong shard is not found by a query for its key. The hash of a key must therefore be PostgreSQL's
  (13 §3), so that coordinators of both kinds agree.
- **Co-located** means: same strategy, same number and types of key columns, same operator families and collations (one `PartitionScheme`,
  `find_partition_scheme`, plancat.c), and partitions that match. The names of columns do not matter.
- **Unique keys are the shards' own.** The parent cannot have one (`cannot create unique index on partitioned table`, `contains partitions that
  are foreign tables`, indexcmds.c:1392). A unique index on every shard that contains the partition key is unique over all.

## 2. Reads of one table

| Statement | Plan of the original |
|---|---|
| `WHERE oid = 42` | the scan of one shard, no Append. Its order is sent. An aggregate only by way of section 4, and LIMIT never: the upper relations belong to the parent, which has no FDW |
| `WHERE oid IN (1, 2)` | the shards that can hold a value; each gets the whole list |
| composite key `(a, b)`, `WHERE a = 3` | hash: all shards. Hash needs every key column, range needs a prefix, list the column |
| two levels, `WHERE tenant = 'b' AND day >= ...` | pruned at each level; the Appends are flattened |
| generic plan, `WHERE oid = $1` | Append with `Subplans Removed: 2`; the other shards are not contacted |
| `oid = (SELECT ...)`, inner side of a nested loop | pruned when the value is known. The transactions on *all* shards have been opened before, by `BeginForeignScan` |
| `ORDER BY amount DESC, oid LIMIT 5` | Merge Append over sorted remote scans. The LIMIT is **not** sent; the coordinator stops fetching, so each shard sends one `fetch_size` |

Conditions, projections and the order of each shard's scan are sent as for one foreign table (05).

## 3. Joins

`try_partitionwise_join` (joinrels.c:1422) makes one join for each pair of partitions, and `postgres_fdw` may then send the join
(`foreign_join_ok`, postgres_fdw.c:5804). The two decisions are separate: a join may run per shard but locally.

**Per shard**, if all of these hold:

1. `enable_partitionwise_join`, and both sides are partitioned with the same scheme.
2. An equality for *every* key column between the same positions of the keys, by the key's operator family and collation, in the join
   condition or implied by equivalence (`have_partkey_equi_join`, relnode.c:2064). For an outer join only its own ON clause counts.
3. No whole row of either side is used (allpaths.c:979, `attr_needed`). `SELECT o FROM ...` prevents it, and so does every row mark: a table that
   is joined in UPDATE, DELETE or `FOR UPDATE` is fetched as a whole row, because `postgres_fdw` has no `GetForeignRowMarkType` (`ROW_MARK_COPY`).
4. The bounds are equal, or `partition_bounds_merge` can pair the partitions, each with at most one of the other side: `[0,100) [100,200) [200,300)`
   with `[0,100) [100,200)` works, with `[0,150) [150,300)` it does not. Hash bounds must be equal.
5. A partition without a partner is dropped for INNER and SEMI joins. For LEFT, ANTI and FULL the outer partition would need an empty
   partner, which does not exist: no partitionwise join (`ra LEFT JOIN rc`), and the same if the inner side was pruned away (joinrels.c:1544).

**Sent as a whole**, if in addition both partitions are on the same server with the same user, and neither has a local condition:

- INNER, LEFT, RIGHT, FULL and SEMI joins, also of more than two tables. ANTI joins are never sent (postgres_fdw.c:5819); they run per shard.
- The conditions of an outer join must all be shippable. SEMI joins need a target without columns of the inner side.
- The costs decide. With `fdw_startup_cost` 100 and `fdw_tuple_cost` 0.2 a join that returns as many rows as its inputs is often done locally;
  a real network needs higher values or `use_remote_estimate`.

A join on another column (`orders.cust` with `customers`), with a local table, or with a foreign table of one server is one join above the Appends.
PostgreSQL does not send a small table to the shards and does not move rows between them. In `orders JOIN items JOIN regions` the
co-located part is still joined on the shards.

## 4. Aggregates, DISTINCT, ORDER BY

`create_ordinary_grouping_paths` (planner.c:4031) chooses for a partitioned input, with `enable_partitionwise_aggregate`:

- **Full**: GROUP BY contains all key columns with the key's collation (`group_by_has_partkey`, planner.c:8208). Each shard's groups are final, so the
  aggregate can be sent with its HAVING (`Relations: Aggregate on ((orders_1) INNER JOIN (items_1))`).
- **Partial**: otherwise, if every aggregate has a combine function. Below the Append is a Partial Aggregate, above it a Finalize Aggregate. The partial
  step runs **on the coordinator** and is never sent: `postgresGetForeignUpperPaths` ignores the stage `UPPERREL_PARTIAL_GROUP_AGG`
  (postgres_fdw.c:6768), as the wire has no form for transition states. `SELECT count(*) FROM orders` fetches one empty row for each row.
- **Neither**: GROUPING SETS, `count(DISTINCT x)`, ordered-set aggregates without the key. The rows go through one Append to one aggregate.

A subquery that groups by the key and is aggregated again (`SELECT sum(c) FROM (SELECT oid, count(*) c ... GROUP BY oid) s`) sends the inner part.

What stays above, though each shard could do it: `ORDER BY` and `LIMIT` over a pushed aggregate (`UPPERREL_ORDERED` and `UPPERREL_FINAL` exist only for the
whole query), DISTINCT (sorted remote scans, Merge Append, Unique), window functions, and joins with the result of a grouped subquery.
`max(oid)` becomes `ORDER BY oid DESC LIMIT 1` with a Merge Append.

## 5. Writes and transactions

| Statement | Original |
|---|---|
| INSERT, COPY | routed row by row; each shard gets batches of `batch_size` (default 1). No batches with RETURNING, row triggers or WITH CHECK OPTION |
| `ON CONFLICT DO NOTHING` | sent. With a conflict target, or DO UPDATE: error (no unique index on the parent) |
| `UPDATE`, `DELETE` with shippable conditions and values | `Foreign Update` / `Foreign Delete`: one statement for each shard that is not pruned |
| with a join | never per shard, because of rule 3 above. One join on the coordinator, then `WHERE ctid = $1` row by row |
| `UPDATE` of the key, row on a shard | the row is changed **and stays where it is**, now on the wrong shard; nothing checks it (`ExecUpdate`, nodeModifyTable.c:2491; ref/update.sgml:347). To move it: DELETE and INSERT |
| `UPDATE` of the key, row in a local partition | moves to the shard, by routing. If that shard's partition is also a target of the UPDATE that comes later: `cannot route tuples into foreign table to be updated` |
| MERGE | error: `cannot execute MERGE on relation`, `not supported for foreign tables` |
| TRUNCATE | sent to every shard |

**Transactions** (`connection.c`, design 04). The first use of a shard starts `REPEATABLE READ` there, or `SERIALIZABLE` if the local transaction is; every
local savepoint level becomes a remote one. COMMIT is sent to all shards in pre-commit, one after the other, or at once with
`parallel_commit`; ROLLBACK likewise with `parallel_abort`. An error at any point before the first remote COMMIT undoes everything.

Failure points that S-8 tests, each with and without `parallel_commit`/`parallel_abort`, and at the top level and in a savepoint:

| Point | Result of the original |
|---|---|
| connecting | 08001; nothing has happened |
| cached connection is dead at the start of a transaction | one reconnect, unnoticed (`GetConnection`) |
| connection lost after the remote transaction began | 08006; the local transaction aborts, the other shards roll back; next transaction reconnects |
| error of a deferred constraint at the first shard's COMMIT | everything rolls back |
| the same at a later shard's COMMIT | the shards before it **stay committed**, the local part and the rest roll back |
| connection lost during COMMIT | the same, and the state of that shard is unknown |
| cancel or timeout during ROLLBACK | connection is closed and not used again |

## 6. Limits of the original, kept

1. No two-phase commit: `PREPARE TRANSACTION` fails after a foreign table was used, and a failure during COMMIT can leave the shards different.
2. No common snapshot. Each shard's snapshot is taken at its first use, so a reader can see half of another transaction. READ COMMITTED
   on the coordinator is REPEATABLE READ on the shards for the whole transaction, not per statement: a second statement does not see newer rows of
   others, and a concurrent update gives 40001.
3. No detection of deadlocks between shards; set `lock_timeout` on the shards.
4. No partial aggregates, LIMIT, DISTINCT, window functions or anti joins on the shards of a partitioned table (sections 3 and 4).
5. No join on the shards for UPDATE and DELETE; no MERGE; no unique, primary or foreign key over the whole table.
6. A generic plan does not prune a partitionwise join: `Subplans Removed` exists only for scans of one partitioned table
   (`orders JOIN items ... WHERE o.oid = $1` asks all shards). A custom plan prunes both sides.
7. Async execution only for foreign scans, joins and aggregates that are direct children of an Append without an order; not for direct UPDATE and DELETE
   (the scans of an UPDATE row by row are async), not below Merge Append and not below a local join or Partial Aggregate per shard (`mark_async_capable_plan`, createplan.c:1140). No parallel workers for foreign scans.
8. All scans of one shard share one connection and take turns.
9. Autovacuum does not analyze foreign tables or their parents. Without `ANALYZE` the plans rest on default sizes.
10. UPDATE never moves a row away from a shard (section 5).
11. A shard gets no DDL from the coordinator, and adding a shard to a hash-partitioned table means moving rows.

## 7. What must be true of goopg

The acceptance is `TestPort_PostgresFdwSharding`. It runs `steps.sql` three times against PostgreSQL's own answers:

- `coordinator.diff`: goopg as coordinator over PostgreSQL shards; replies, plans and the statements that arrive at each shard.
- `shards.diff`: goopg as the shards of a PostgreSQL coordinator. This is the measure for goopg as a remote server.
- `both.diff`: goopg on both sides, answers only.

A proxy in front of each shard decodes the protocol, so all shards are measured alike; the remote `EXPLAIN`s of `use_remote_estimate` are left out.
A new difference fails the test, and one that has gone must be removed from the list. Rows must always be the same; only plans may be listed.

| Task | Sections of `steps.sql` | Goal: no entry left with the reason |
|---|---|---|
| S-3 joins | joins on the key | `partitionwise`, `join` |
| S-4 aggregates | aggregates, order and limit | `partitionwise`, `aggregate`, `group`, `sort` |
| S-5 writes with joins | UPDATE and DELETE | `dmljoin`, `inherit` |
| S-6 placement | placement, moved rows, partitions come and go | any |
| S-7 pruning | one shard for a key, pruning at run time | any |
| S-8 transactions | its own test, over the same proxy, which can cut a connection at a chosen statement | — |
| S-9 parallel shards | asynchronous scans | any |

Differences in `Output` lines and names (P18-6 to P18-12) are cosmetic and come last. The costs of goopg must follow PostgreSQL's closely enough to send the same
joins with the three settings that the script uses: defaults, `fdw_startup_cost` 1000 with `fdw_tuple_cost` 10, and `use_remote_estimate`.
