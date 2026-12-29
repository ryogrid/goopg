# 16 — Sharding with foreign partitions

- Status: accepted (reviewed 2026-12-24 for fidelity to the original; all findings are incorporated)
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
ALTER SERVER s1 OPTIONS (ADD async_capable 'true');  -- each server; without it the shards are scanned one after another
SET enable_partitionwise_join = on;       -- both are off by default
SET enable_partitionwise_aggregate = on;
```

- **Placement is the coordinator's.** It computes the partition of a row; a shard knows nothing about bounds and accepts any row that is written
  to it directly. A row on the wrong shard is not found by a query for its key. The hash of a key must therefore be PostgreSQL's
  (13 §3), so that coordinators of both kinds agree.
- **Co-located** means: same strategy, same number and types of key columns, same operator families and collations (one `PartitionScheme`,
  `find_partition_scheme`, plancat.c), and partitions that match. The names of columns do not matter.
- **Collations must be the same everywhere**, also in version. Merge Append and merge joins trust the order in which a shard returns text, and
  range bounds on text are compared by the coordinator. A different order gives wrong results, not slow ones (postgres-fdw.sgml:97, 666).
  Columns with the "default" collation depend on how each server was initialised. This counts for goopg next to PostgreSQL as well.
- **Unique keys are the shards' own.** The parent cannot have one (`cannot create unique index on partitioned table`, `contains partitions that
  are foreign tables`, indexcmds.c:1392). A unique index on every shard that contains the partition key is unique over all *as long as every row is on its right shard*. An UPDATE of
  the key breaks that (section 5), and the same key can then be inserted again on the right shard. A CHECK constraint with the bounds on
  each shard's own table prevents both; for hash that is `satisfies_hash_partition`, for which the parent has to exist on the shard.
- **Defaults and sequences belong to the parent on the coordinator.** A routed INSERT sends every column of the foreign table, so the defaults and
  serial columns of the shard's table never apply: a column without a default on the coordinator arrives as NULL.
- **Reference tables.** Nothing tells the planner that a table is copied to every shard. A copy that is partitioned by the same key joins on the shards;
  a table on one server or on the coordinator is joined above the Appends, or by parameter (section 2).
- **Statistics.** `ANALYZE orders` samples every shard through the wrapper and gives the parent and the partitions statistics; `ANALYZE orders_1`
  one partition. It has to be run by hand after loading and after large changes, as autovacuum never does it. `steps.sql` runs it once, after
  the loads; its tables are smaller than the sample, so all rows are read and the statistics do not vary.

### Settings for speed

| Setting | Default | Use |
|---|---|---|
| `enable_partitionwise_join`, `enable_partitionwise_aggregate` | off | joins and aggregates per shard (sections 3 and 4); more planning time |
| `async_capable` (server, table) | false | the scans of an Append run at the same time |
| `fetch_size` (server, table) | 100 | rows for each FETCH |
| `batch_size` (server, table) | 1 | rows for each remote INSERT |
| `use_remote_estimate` (server, table) | false | costs from the shard's own EXPLAIN, and parameterized scans. Several round trips to each shard for each plan |
| `fdw_startup_cost`, `fdw_tuple_cost` (server) | 100, 0.2 | higher values for a real network, so that whole joins and aggregates are sent |
| `parallel_commit`, `parallel_abort` (server) | false | end the transactions of all shards at the same time |

## 2. Reads of one table

| Statement | Plan of the original |
|---|---|
| `WHERE oid = 42` | the scan of one shard, no Append. Its order is sent. An aggregate only by way of section 4, and LIMIT never: the upper relations belong to the parent, which has no FDW |
| `WHERE oid IN (1, 2)` | the shards that can hold a value; each gets the whole list |
| composite key `(a, b)`, `WHERE a = 3` | hash: all shards. Hash needs every key column, range needs a prefix, list the column |
| two levels, `WHERE tenant = 'b' AND day >= ...` | pruned at each level; the Appends are flattened |
| generic plan, `WHERE oid = $1` | Append with `Subplans Removed: 2`; the other shards are not scanned. With `use_remote_estimate` planning has already sent EXPLAINs to all of them, and so opened transactions there |
| `oid = (SELECT ...)` | pruned when the value is known. The transactions on *all* shards have been opened before, by `BeginForeignScan` |
| small local table joined on the key | with `use_remote_estimate`: nested loop over `WHERE oid = $1`, pruned for each value. Without: `postgresGetForeignPaths` makes no parameterized paths (postgres_fdw.c:1053), so all shards are read whole |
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
| `UPDATE` of the key, row in a local partition | moves to the shard, by routing. If that shard's partition is also a target of the UPDATE, before or after: `cannot route tuples into foreign table to be updated` |
| MERGE | error: `cannot execute MERGE on relation`, `not supported for foreign tables` |
| TRUNCATE | sent to every shard |

**Transactions** (`connection.c`, design 04). The first use of a shard starts `REPEATABLE READ` there, or `SERIALIZABLE` if the local transaction is; every
local savepoint level becomes a remote one. COMMIT is sent to all shards in pre-commit, one after the other, or at once with
`parallel_commit`; ROLLBACK likewise with `parallel_abort`. An error at any point before the first remote COMMIT undoes everything.

**Order.** The shards are committed in the order of the connection hash table, which is not that of first use: the bucket of the user mapping's OID,
then the time of creation (`hash_seq_search`; 8 buckets, one more for each entry above 8). The order decides which shards survive a failed COMMIT,
so users can see it. goopg follows it: `connCache.entries` is kept in the order of that table.

**A concurrent change** of a row that a sharded UPDATE or DELETE wants gives 40001 from the shard, since the remote transaction is REPEATABLE READ.
Only rows of local targets are checked again (EvalPlanQual); see the deviations in the README.

Failure points, as `TestPort_PostgresFdwShardingTransactions` runs them. "Before" and "after" mean the position in the order of the commits.

| Point | One after the other (default) | `parallel_commit`, `parallel_abort` |
|---|---|---|
| connecting | 08001, and the local transaction aborts | the same |
| the cached connection turns out dead when its transaction starts | one reconnect, unnoticed (`GetConnection`) | the same |
| connection lost later in the transaction | error; the other shards roll back; the next transaction connects again | the same |
| COMMIT fails on one shard (deferred constraint, connection lost) | shards before it stay committed, those after it and the local part roll back | COMMIT has gone to all shards before the first reply is read, so **all others stay committed**; the local part rolls back |
| the local COMMIT fails after the remote ones: 40001 of SERIALIZABLE, errors of NOTIFY | every shard stays committed (`CallXactCallbacks`, xact.c:2281, comes before :2329 and :2339) | the same |
| deferred constraints of local tables | checked before the remote COMMITs, so everything rolls back | the same |
| statement cancelled or timed out | cancel request to the shard, then ABORT; if the shard does not answer in 30 s the connection is closed | cancel requests and ABORTs go to all shards at once |

In a savepoint:

| Point | Result |
|---|---|
| a shard reports an error | `ROLLBACK TO` undoes the work of all shards since the savepoint; the transaction goes on |
| connection lost | `ROLLBACK TO` works locally, but the entry stays marked: the next use of that shard, and COMMIT, fail with 08000 `connection to server "s1" was lost` (`pgfdw_reject_incomplete_xact_state_change`, connection.c:1346). In the order of the commits: **the shards before it stay committed**, those after it roll back, with `parallel_commit` as without |
| connection lost at RELEASE | the savepoint is gone already, so the whole transaction rolls back |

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

## 7. goopg today

At 19155cd1c:

| Part | State |
|---|---|
| Scans, pruning at all three stages, Merge Append | done (P17-4, -5, -7) |
| Joins per shard | inner joins of two base tables with equal bounds and one level, local tables only (`partitionwisejoin.go`) |
| Aggregates per shard | none; `enable_partitionwise_aggregate` is accepted and has no effect |
| Joins and aggregates sent whole | done for tables of one server; of a partition that pruning leaves only with the partitionwise settings (design 13) |
| UPDATE and DELETE with a join | right rows; the plan reads the other table once for each target partition and does not send its conditions |
| INSERT and COPY, transactions, async | done; compared here for the first time over several servers |

Most of what is missing is core work: partitioned join relations, grouping for each child and Finalize over an Append have nothing to do with the
wrapper and are tested on local tables first. The wrapper is then asked for each child with the calls it has. One larger change
is needed for S-4: `pushForeignUpper` (`internal/optimizer/foreignupper.go`) works on finished nodes, but the question has to be put at the
grouping stage, for each child and against the local paths (13 §9).

## 8. What must be true of goopg

The acceptance is `TestPort_PostgresFdwSharding`. It runs `steps.sql` three times against PostgreSQL's own answers:

- `coordinator.diff`: goopg as coordinator over PostgreSQL shards; replies, plans and the statements that arrive at each shard.
- `shards.diff`: goopg as the shards of a PostgreSQL coordinator. This is the measure for goopg as a remote server.
- `both.diff`: goopg on both sides, answers only.

A proxy in front of each shard decodes the protocol, so all shards are measured alike; the remote `EXPLAIN`s of `use_remote_estimate` are left out.
A new difference fails the test, and one that has gone must be removed from the list. Rows must always be the same; only plans may be listed.

| Task | Is | Size | Needs | Sections of `steps.sql` | No entry left with |
|---|---|---|---|---|---|
| S-1 design, S-2 test | this document, `TestPort_PostgresFdwSharding` | M | — | all | — |
| S-3 joins | P17-11 | L | P17-7 (done) | joins on the key | `partitionwise`, `join` |
| S-4 aggregates | P17-12 | L | S-3 | aggregates, order and limit | `partitionwise`, `aggregate`, `group`, `sort` |
| S-3b unequal bounds | P17-13, `partition_bounds_merge` | L | S-3, after S-4 | joins of `ra` with `rc`; a listed difference until then | `partitionwise` |
| S-5 writes with joins | P17-10 | L | P16-11 | UPDATE and DELETE | `dmljoin`, `inherit` |
| S-6 placement | tests, repairs; text keys in all three runs | M | — | placement, moved rows, partitions come and go | any |
| S-7 pruning | tests, repairs; with and without `use_remote_estimate` | M | P17-4, -5 (done) | one shard for a key, pruning at run time | any |
| S-8 transactions | `TestPort_PostgresFdwShardingTransactions`: `transactions.sql`, serial and parallel; the proxy cuts a connection at a chosen statement; `f1` to `f3` are placed in the commit order of each coordinator | M | — | — | — |
| S-9 parallel shards | `async_capable` on; plans and times | M | S-3, S-4 | asynchronous scans; the others run with it off | `async` |
| S-10 user documentation | sections 1 to 6 for users | S | all | — | — |

S-6 and S-8 depend on nothing and can start now.

Differences in `Output` lines and names (P18-6 to P18-12) are cosmetic and come last. The costs of goopg must follow PostgreSQL's closely enough to send the same
joins with the three settings that the script uses: defaults, `fdw_startup_cost` 1000 with `fdw_tuple_cost` 10, and `use_remote_estimate`.

## 9. Custom plans (S-11)

Oracle: `plancache.c` (`GetCachedPlan`, `choose_custom_plan`, `cached_plan_cost`), `clauses.c` (`eval_const_expressions`, Param), `prepare.c`.

Why: with `enable_partitionwise_join` a join on `k = $1` asks all shards in a generic plan, because an Append of joins is not pruned at run time. With the
value known the planner keeps one partition and sends it the whole join (with `enable_partitionwise_join`). Estimates of `$1` conditions are better too.

**Before.** The planner never saw a value.
| Statement | Planned | Then |
|---|---|---|
| SQL `EXECUTE`, `EXPLAIN EXECUTE`, `CREATE TABLE AS EXECUTE` | at each execution, not cached | custom plans cost no more planning |
| extended protocol, foreign tables | at each execution, not cached; the wrapper alone reads the values (`boundParams`) | the same |
| extended protocol, local tables | once, in the cache of the server (`plancache.go`), shared by the sessions | see below |
| PL/pgSQL statements | at each execution, with the values as text in the statement | already custom |

**The choice** is `planSource` in `postmaster/customplan.go` (`wantsCustom` is `choose_custom_plan`, `get` is `GetCachedPlan`), as in PostgreSQL: no parameters: generic; `plan_cache_mode`; the
caller's option (`CURSOR_OPT_CUSTOM_PLAN`, `CURSOR_OPT_GENERIC_PLAN`); five custom plans; then generic if its cost is below the average of the custom ones.
Custom costs include `1000 * cpu_operator_cost * (nrelations + 1)`. If the first generic plan loses, it is not executed.
The counters and costs belong to the prepared statement of the session (`preparedStatement`, `preparedStatementDef`), not to the shared cache.
A generic plan comes from the shared cache or is put there, as now; a custom plan is never cached.

**The values** go to the planner with the planning catalog (`ParamValueOf`, next to `ParamTypes`), read only when a parameter is met. Names and operators are resolved with the parameter's type, as in the
analysis of PostgreSQL; only then a Param becomes a Const of that type (`eval_const_expressions`). Doing it earlier would resolve `$1` as a literal of
unknown type. The planner core does this for all relations. A wrapper sees constants or parameters and nothing of the choice, so `boundParams` goes away.
`EXPLAIN EXECUTE` shows the constants, and selectivities and pruning use them without further changes.

**Deviation: when a custom plan cannot be better.** PostgreSQL plans an unnamed statement again for every Parse, and a named one five times. goopg's shared
plan makes `pgbench -M extended` fast. A generic plan stays in use, without a custom one, if each of its relations is a plain local table read by a unique
index with an equality for every key column: its choice does not depend on the values. Only `num_custom_plans` and the constants in `EXPLAIN` would differ, and
`EXPLAIN` does not take this way. An INSERT of VALUES has no relation to read and falls under the same rule.

**Invalidation.** The counters stay when a relation changes, as in PostgreSQL; the generic cost is that of the last generic plan. The shared cache is cleared
by DDL and ANALYZE as now, and the epoch check of `planCache.Get` stays. A statement with a changed result type fails as now.

Costs are compared, so an UPDATE, DELETE, INSERT or MERGE now costs what its input costs (`create_modifytable_path`); it was a constant.

**Utility statements** with a query inside (`CREATE TABLE AS`, `DECLARE CURSOR`, `EXPLAIN`) are always planned with the values, as they are not cached.

**PL/pgSQL, SPI, SQL functions.** A statement of a SQL function, and one of PL/pgSQL with `$n`, is planned at each call and therefore always with the
values, unless `plan_cache_mode` asks for the generic plan. Nothing else changes in PL/pgSQL while variables are text in the statement. When they become bound parameters (P15-28), each
statement gets the same counters, and `EXECUTE ... USING` the option CUSTOM. One-shot statements (simple protocol) have no parameters.

**Views and columns.** `pg_prepared_statements.generic_plans` and `custom_plans` show the counters.

Tests: the sharding statements with `$1` in the first five executions and in the sixth and seventh; `plan_cache_mode`; regress `plancache`; a table with skewed values, for
which PostgreSQL keeps custom plans, and one for which it changes to the generic plan, compared by `pg_prepared_statements`; `pgbench` in all three modes.

## 10. Parallel shards (S-9)

With `async_capable` the scans of an Append run at the same time on all shards. The marks (`Async Foreign Scan`) are those of PostgreSQL for the 40
statements compared, with partitionwise joins and aggregates off and on.

**Sorted input.** Windows, `count(DISTINCT)` and ordered aggregates without GROUP BY look at every path of their input, not only the cheapest one, as
`create_one_window_path` and `add_paths_to_grouping_rel` do. A Merge Append of sorted remote scans is then chosen over a sort at the coordinator.

**Values.** The text of a remote value of a usual type is read directly (`serverText` in `executor/fdwvalue.go`), without a call of the input function.
What it does not know for certain it leaves to that function.

**Describe.** A plan with a foreign table is not kept for the next execution, but the columns of its result are (`planCache.results`, `resultDesc` upstream).
Clients send Describe with every execution of a prepared statement, and each one planned the statement a second time.

**Time**, best of three, ms. Three shards on one host, 300000 orders and 900000 items; the last two columns are the same data in local tables. The host was
busy with other work, so only large differences mean anything.

| Statement | goopg | PostgreSQL | goopg, one server | PostgreSQL, one server |
|---|---|---|---|---|
| all rows of `orders` | 708 | 739 | 534 | 193 |
| `count(*)` | 185 | 173 | 13 | 13 |
| `count(DISTINCT)` | 469 | 239 | 120 | 15 |
| GROUP BY region | 317 | 421 | 48 | 58 |
| GROUP BY key of `items` | 320 | 257 | 1659 | 266 |
| join on the key, `count(*)` | 1498 | 1102 | 355 | 167 |
| join on the key, sum by region | 2296 | 1699 | 533 | 293 |
| join on the key, top 10 | 2710 | 2221 | 2485 | 985 |
| rank over a window | 1674 | 1093 | 867 | 460 |
| one order by key | 3.4 | 1.3 | 0.4 | 0.3 |

**Instructions** (user, millions, least of three runs), which other work on the host does not change. The same data; TPC-H queries with the constants changed for
its size. Plans and statements sent are PostgreSQL's in all 19 statements compared, up to columns in `Output`: goopg leaves out one that nothing reads.
The PostgreSQL here is built with assertions and does more than a usual one, so a ratio of 1 is not yet equal speed. "Estimate" is with `use_remote_estimate`.

| Statement | coordinator goopg | PostgreSQL | estimate: goopg | PostgreSQL | shards goopg | PostgreSQL |
|---|---|---|---|---|---|---|
| all rows of `orders` | 3559 | 6797 | 3557 | 6729 | 3787 | 2243 |
| `count(*)` | 425 | 826 | 425 | 826 | 954 | 684 |
| `count(DISTINCT)` | 2114 | 1945 | 2029 | 1945 | 1314 | 915 |
| GROUP BY priority | 1208 | 2196 | 1208 | 2196 | 1655 | 1286 |
| join on the key, `count(*)` | 5194 | 10152 | 1421 | 1770 | 9107 | 5184 |
| join on the key, sum by priority | 10351 | 19072 | 6231 | 11048 | 14741 | 10539 |
| join on the key, top 10 | 10941 | 18625 | 1055 | 2798 | 12060 | 10080 |
| three tables | 4213 | 10425 | 1093 | 1818 | 8302 | 4699 |
| top 5 of `orders` | 5 | 39 | 6 | 40 | 5090 | 1698 |
| Q12 | 746 | 1889 | 75 | 35 | 3219 | 3732 |
| Q4 | 1314 | 4475 | 78 | 34 | 4016 | 3281 |
| Q18 | 3765 | 12928 | 4865 | 15418 | 23192 | 19925 |

Where the shards do all the work, as in Q12 with estimates, only planning is left to the coordinator, and goopg's costs more. A goopg shard needs most
in comparison for the top 5: its scan reads all columns of each row, PostgreSQL only those of the sort key. A join sent whole returns rows without columns to a
partial aggregate; the projection between visited all columns of both tables for each of them and now only those that are read (2170 before, 1421 now).

**Planning.** PostgreSQL prunes partitions before it makes paths; goopg planned with all of them and, when one was left, again without the others.
`pruneBeforeScan` prunes by the WHERE clause of a query on one table before the scans are made. For joins and UPDATE, `stopWhenPruned` ends the first
planning in the join search, before any path is made. It does so only for a statement of one query level without views: another level can use the same
FROM item of a view with other partitions. Thousands of user instructions at the coordinator per prepared statement, three shards:

| Statement | at first | now | PostgreSQL |
|---|---|---|---|
| one order by key | 4177 | 945 | 329 |
| order and items by key | 8955 | 2690 | 684 |
| UPDATE by key | 3885 | 1353 | |

**What is left.** The statements sent for one key are the same as PostgreSQL's, one for one. The rest of the planning is spread over many passes, and a
join still resolves its conditions twice. A Merge Append copies each row once; PostgreSQL does not copy it.

`bench/sharding/tpch_shards.sh` sets up TPC-H `orders` and `lineitem` over any number of servers and shows what Q18, Q12 and Q4 send to them.

**Over a network.** Round trips (changes from request to reply on the connections to the three shards) of the second run in a session, scale
factor 0.05, `use_remote_estimate`, a relay between coordinator and shards that delays each direction and passes 1 Gbit/s:

| query | goopg | PostgreSQL | bytes received | ms with 20 ms delay, goopg | PostgreSQL |
|---|---|---|---|---|---|
| Q18 | 417 | 429 | 25.2 M | 9919 | 10350 |
| Q18 without customer | 143 | 155 | 4.6 M | 6285 | 6925 |
| Q12 | 42 | 42 | 72 k | 1960 | 1919 |
| Q4 | 42 | 42 | 78 k | 1878 | 1888 |
| Q18 by `order_qty` | 94 | 94 | 2.0 M | 4004 | 3959 |
| Q12 with the join in a CTE | 36 | 36 | 68 k | 1614 | 1642 |

The delay of 20 ms shows which trips wait for each other: the time divided by 40 ms, whatever else the host does. Most are the EXPLAINs of remote
estimates, which both send one shard after the other. A new connection takes 7 more per shard. `TestPort_PostgresFdwRoundTrips` keeps the numbers from
exceeding PostgreSQL's.

An `EXISTS` that cannot become a join (`o_custkey = 7 OR EXISTS (SELECT … FROM lineitem WHERE l_orderkey = o_orderkey AND …)`, `NOT EXISTS` in an OR,
one in a target list) has two plans as in PostgreSQL: the query for each outer row, and one that fetches the inner side once and hashes it
(`exists_hashed.go`; `make_subplan`, `convert_EXISTS_to_ANY`, `fix_alternative_subplan`). 36 round trips for one partition instead of 24845, 111 for all
three where PostgreSQL has 137: the partitions of a table share the hash table here, there each has its own.

## 10a. Round trips of asynchronous scans (S-17)

Upstream runs only the FETCH of an async scan concurrently. START TRANSACTION, DECLARE CURSOR, CLOSE and, without
`parallel_commit`, COMMIT are sent to one connection after the other, and each answer is waited for. With 9 partitions on a server
3.7 ms away these are 100 ms, as long as the partitions themselves take in TPC-H Q18 at scale factor 1.

goopg sends the same statements, as separate protocol messages in the same order per server, but for async scans it

- sends the first FETCH behind the DECLARE (`client.Conn.SendQueryAhead`). The answer to the DECLARE is read first and its error is the one
  that is reported; the FETCH then fails too, and its error is dropped. When only the DECLARE has been answered, the Append goes on waiting;
- keeps the CLOSE as the connection's pending request (`pendingClose`). When the Append has closed all its scans it reads the answers
  (`ForeignAsyncScanState.Ended`): one round trip for all servers. An error is so one of the statement that failed, not of the next one, and comes before
  the COMMIT of another server. An abort reads an answer if it is there, and cancels otherwise.

START TRANSACTION (S-23) is sent when an async scan is begun, and is the connection's pending request (`pendingStart`) until all scans of the
Append, or of the cursor that is declared, are begun (`ForeignAsyncScanState.Begun`). This is one round trip for all servers and not one for
each. Nothing is sent before the answer is read: if the cached connection turns out to be dead, nothing has been done on it, and it is made
anew as in upstream's `GetConnection`, for all scans that have it. An error is reported by the same statement as before. Below a savepoint the
answer is waited for at once.

## 10b. Remote estimates of several servers at once (S-17)

With `use_remote_estimate` the planner asks a server with EXPLAIN for the cost of each path that it could send there, and START TRANSACTION comes before
the first one. Upstream, and goopg until now, waits for each answer before it plans the next partition. 16 PostgreSQL shards with a round trip
of 4 ms, TPC-H-like data of scale factor 0.2, second and later runs in a session, ms (busy host):

| query | planning, one after the other | planning, overlapped | execution, both | PostgreSQL, planning | PostgreSQL, execution |
|---|---|---|---|---|---|
| Q12 with the join in a CTE | 903–943 | 77–213 | 73–331 | 739–1296 | 250–637 |
| Q18 by `order_qty` | 987–1193 | 130–316 | 376–808 | 695–1329 | 432–939 |
| Q12 | 1234–1539 | 108–253 | 1017–2627 | 927–1231 | 1207–1900 |
| Q18 | 1778–2024 | 212–343 | 1638–3109 | 1770–2369 | 3678–7120 |

The statements for different servers do not depend on each other. While one server answers, the partitions on the others can be planned.

**What the core offers.** Two things in `optimizer/fdwapi.go`, both optional and without any knowledge of a wrapper:

- `FdwWaitRoutine`, an interface that the routine of a wrapper can have: `PlanningWaitsFor(scan *ForeignScan) any` names what its planning
  callbacks for this table, or for a join or grouping of it, may wait for. It is a comparable value, nil if they never wait. postgres_fdw gives the server's OID if `use_remote_estimate`
  is on for the table, else nil.
- `FdwEnv.Wait()`, which a callback calls after it has sent a request and before it reads the answer. The core may plan other relations before it
  returns. Where there is nothing else to do it returns at once.

A wrapper without the interface, a local table and a wrapper that never calls `Wait` are planned as before.

**`planState.overlapped(keys, f)`** (`optimizer/overlap.go`) replaces the `for` of a loop over relations. `keys[i]` is the value of `PlanningWaitsFor`
for relation i; `f(i)` plans it and returns false to end the loop.

- With fewer than two different keys that are not nil it is the plain loop: no coroutine is made for one server, without remote estimates, or for local tables.
- Otherwise there is one coroutine (`iter.Pull`) for each key, which runs `f` for the relations of that key in their order. Those without a key are run
  by the caller, before the others.
- The coroutines are resumed in turn, in the order of their first relation. `Wait` gives the turn to the next. When all have had a turn, the first reads
  its answer, for which it has waited one round trip; the others' have arrived meanwhile. No answer is polled for.
- **One goroutine runs at any time.** A coroutine switch is a direct hand-over, so nothing in the planner needs a lock, and there are no data races. What
  can differ from the plain loop is only the order in which bodies that contain a `Wait` are interleaved.

Loops that use it: the sizes and then the paths of the members of an Append (`sizeAppendMembers`, `addAppendRelChildPaths`), `partitionBuilder.level`,
the joins of partitions (`tryPartitionwiseJoin`), their grouping (`groupPartitions`), base relations of a join search (`sizeForeignRels`,
`addForeignPaths`), and scans outside a join search (`planForeignLeaves`). Joins of the search itself, the last ORDER BY and LIMIT stay as they are.

**Same statements.** A key is a server, and connections belong to a server and a user, so one connection is used by one coroutine only. Several partitions
on a server are planned one after the other, and each server gets the same statements in the same order as without this. What a body computes must not
depend on the bodies of other servers. Two things did:

- `RelationIndex`, which is the alias of a subquery in the remote SQL (`s5`), counts the joins of members that exist. `tryPartitionwiseJoin` gives each
  member its number before the loop.
- `derive`: which side of an equality of a class is on the left is decided by the first relation that asks for its clauses. If such an equality
  compares two foreign tables on different servers, the paths of the base relations are made in a plain loop (`deriveTogether`); their sizes still
  overlap. Members of partitioned tables have their own copies of the clauses.

More statements than before are sent only where the loop ends early. With row marks (`FOR UPDATE`) `level` refuses the first member, so that loop stays a
plain one. A grouping without any path for one partition, or an error, can leave EXPLAINs sent to other servers that the plain loop had not reached.

**Nested partitions.** Where a member is partitioned itself, the numbers of its joins are not known beforehand, and that level stays a plain loop; the level
of its partitions, where the servers are, overlaps. A loop inside a coroutine is a plain loop. So coroutines are never nested. The members of an
Append are a flat list for all levels, so their estimates overlap across them. With 12 months of 16 shards the joins of partitions take 12 round trips and not 192.

**planState.** Its fields are of three kinds. Memos (`fdwMemo`, `indexFiles`, …) can be filled in any order. Fields that hold for the time of a call
(`draft`, `lock`, `parent`, `ctes`, `viewOwner`, …) are set where a query level is planned, and no body of these loops plans one. `Wait` checks this: it does not
give up its turn if a query level is being planned that was not when the loop began (`depth`), or if `draft` has been changed.
`fdwErr`, the first error of a wrapper, is kept per relation during the loop, see below.

**Errors.** Upstream reports the first error in the order of the partitions, and stops there. With the plain loop goopg does the same. In `overlapped`, when
`f(i)` fails, no relation after i is begun, and coroutines that are at one after i are stopped; those at a relation before i go on until
they have passed i. The error of the smallest i is reported, which is the one of the plain loop, also if two servers fail.

The price: a server after the failed one may have an open EXPLAIN, which the abort cancels. If that server does not answer at all, the abort waits for it up
to 30 seconds and gives a warning, as upstream does for an asynchronous FETCH; the plain loop would not have asked it. With several such servers
`parallel_abort` makes that one wait instead of one for each.

**Panics.** A panic in a coroutine goes on in the caller of `next`, as if the loop had been plain (`iter.Pull` does this); the `recover` of the planner turns
it into an error, and `planningStopped` ends the first planning. `overlapped` stops the other coroutines in a `defer`. A stopped one gets a private panic value out of `Wait`, which
unwinds its frames with their `defer`s and is caught at the bottom of the coroutine, so none is left behind. The stack that is logged for a panic is that of the loop, not of the
coroutine.

**Locks.** No callback may hold a mutex when it calls `Wait`, which its comment says. postgres_fdw holds none: the connection cache belongs to the session, and the
functions of the catalog release theirs before they return. No code of the server binds a goroutine to a thread (`LockOSThread`). The activity of a backend is found by the labels of
the goroutine, which a coroutine inherits.

**postgres_fdw.** `remoteEstimate` gets the connection with START TRANSACTION as its pending request (§10a) and calls `Wait` if there is one; then reads that
answer, sends EXPLAIN, makes it the pending request (`pendingEstimate`), calls `Wait`, and reads the answer.

- **Unread answers.** After an error, answers of other servers can be unread. They are pending requests like the FETCH of an async scan. The abort of the
  transaction, or of the savepoint, treats them as that: an answer that is there is read, else the statement is cancelled (`pgfdw_cancel_query`). If
  a connection is used again without an abort, `getConnection` processes the pending request first. COMMIT and RELEASE do so too (`finishPending`); an
  EXPLAIN that failed fails them, since the remote transaction is lost. Whoever reads an answer leaves it, or its error, in the request for its owner.
- **Dead connections.** START TRANSACTION is read before anything else is sent, so a cached connection that is dead is replaced as in §10a.
- **Savepoints.** Below a savepoint START TRANSACTION and SAVEPOINT are waited for at once, as in §10a. Only the EXPLAINs overlap.
- **Cancel and statement_timeout** end the wait for the answer that is being read, by the context of the statement as before. This is the error of relation i above. The relations before it
  that still wait end in the same way, as the context is done, and the abort cancels the open EXPLAINs. While other coroutines run, nothing waits, so there is no place where a cancel is not noticed.

**Not changed.** The transaction and all statements are those of upstream.

**Tests.** `optimizer/overlap_test.go`: order of turns, one key, no key, every combination of two errors compared with the plain loop, errors that are only noted, panic and stop with
`defer`s, a loop in a loop, another query level, `deriveTogether`. `postgresfdw/estimate_pending_test.go`: COMMIT and abort with an unread EXPLAIN or START TRANSACTION, on good and
dead connections. `TestPort_PostgresFdwEstimates` makes EXPLAINs wait by locks on the shards: three servers are asked at the same time; plans with costs equal to those of the same partitions on one
server, which is the plain loop; a cancel in a savepoint and of the statement; two servers that fail, the later one first; the session afterwards. The comparisons with PostgreSQL run as before.
By hand: plans with costs, and the statements in the logs of 16 shards, of 26 queries with and without partitionwise joins, equal byte for byte to those of the version before.

### New connections

The first query of a session connects to all servers. A connection takes the TCP handshake, the negotiation of TLS and the login (one round trip each, more with a password), five `SET`
and START TRANSACTION. One server after the other, with 16 shards 4 ms away, planning a join with a grouping took 0.67–0.78 s as the first query of a session and 0.09–0.11 s as the second (a busier hour: 1.2–1.3 s and 0.2 s): five sixths of it is connecting.
As below, the first takes 0.16–0.20 s.

`getConnection` with `later`, which is called for remote estimates and for async scans, therefore only begins the connection (`startConnect`). It is the
pending request of the `RemoteConn` that is returned (`pendingConnect`), and is processed where START TRANSACTION was before: after `FdwEnv.Wait` in `remoteEstimate`, and in `Begun` for the scans of an
Append or of a declared cursor. All other callers wait for it, in `getConnection`: writes, ANALYZE, IMPORT, scans that are not async.

**What runs where.** The session does everything that needs the session or the catalog, before the server is asked (`newConnector`): options of server and mapping, `application_name` with its escapes,
SCRAM keys, and `check_conn_params`, so that a missing password is an error without any packet. A user mapping that does not exist is found even earlier.
A goroutine then does only network work on a `client.Conn` that nobody else has (`pendingConnect.run`): connect, the check that the password was used (`pgfdw_security_check`, with values that were read
before), the `SET` commands, START TRANSACTION, and a SAVEPOINT for each level of the local transaction. This is the order of upstream, on each connection. The goroutine does not touch the session, the catalog or the planner; it hands its result over by
closing a channel. Before that, `RemoteConn.Conn` is a closed connection, so that code that forgets to process the request gets an error and no crash.
It is a real goroutine and not one of the coroutines above, since libpq's `PQconnectPoll` is a blocking function here.

**Which error.** That of the first server in the order of upstream, also if a later one refuses first:

- In planning, `overlapped` picks the error of the first relation, as above.
- Scans are processed in the order in which they were begun. If beginning a scan fails at once (no mapping, no password, no permission), the scans before it are processed first, and an error of theirs is the one
  reported (`membersBegun`, and `begun` in `BeginForeignScans`). This was missing for START TRANSACTION, too.

Text, detail and SQLSTATE come from the same function as for a connection that is waited for. With a limit on the number of connections that is too small for all servers (`max_connections` of a cluster that holds several shards, `CONNECTION LIMIT`), the
statement fails as before, but it depends on the time which of the servers is refused, and so which one is named. A statement that succeeds makes the same connections as without this.

**Connections upstream would not have.** Pruned partitions are not begun, neither with initial nor with run-time pruning, so their servers are not asked; EXPLAIN without ANALYZE does not begin scans. What remains is
an error: servers after the one that fails may have seen a login already. That connection is given up and not kept in the cache, so `postgres_fdw_get_connections` shows what upstream shows;
only the log of that server tells. The same if planning ends without the estimate (above).

An estimate can also fail when the connections after it are made already: a table that is missing on the second server. Such a connection is marked (`connEntry.unasked`)
until the loop over the relations has ended, which knows whether a plain loop had come to the relation that asked for it (`FdwEnv.Reached`). If not, the end of the (sub)transaction closes it
without waiting for the EXPLAIN on it. For scans there is no such case, since upstream connects to all servers before the first DECLARE.

**End of the transaction.** A `pendingConnect` that was not processed is dropped at COMMIT, at ABORT, and at the end of the subtransaction that began it (`dropConnect`), without waiting, a command to the server or a warning. The goroutine's context is
cancelled; whoever comes last, goroutine or session, closes the connection. So the 30 seconds that an abort may wait for an unread EXPLAIN do not apply here.

**Cancel, statement_timeout** end the wait, and with the context also all connections that are being made. `connect_timeout` has no effect in postgres_fdw, as upstream (`libpqsrv_connect_params` drives `PQconnectPoll` itself); a server that does not answer is waited for until
the statement is cancelled. What is new is that the others are connected meanwhile.

**Invalidated connections.** The state of server and mapping is taken before the options are read, and the entry counts as used by the transaction from then on. A change while connecting marks it (`invalidated`), and it
is closed at the end of the transaction, like one that changed after connecting.

**A connection of an earlier statement.** The goroutine ends with the statement that began it. If a later statement of the transaction finds such a connection, it connects anew instead of reporting a cancel that nobody asked for.

**A cached connection that is dead.** START TRANSACTION is sent to it without waiting, and the statement may fail elsewhere before the answer is read. The abort then asks the socket whether the server has hung up (`PeerClosed`),
since `ConsumeInput` knows only what the goroutine that reads has got so far, unlike libpq's. A connection that is lost while the abort cancels START TRANSACTION is closed without a warning, too: nothing was done on it.

**Several users.** After a failure all scans that have the `RemoteConn` get the same error (`failedConnect`). If the server refused START TRANSACTION or SAVEPOINT, the connection
counts as lost until the local transaction ends, as in `begin_remote_xact`. `postgres_fdw_get_connections` does not show a connection that is still being made.

**What `pg_stat_activity` shows.** The session waits in `PostgresFdwConnect` until the transaction is begun, also during the `SET` commands, for which upstream shows `PostgresFdwGetResult`.

**A connection that breaks** before START TRANSACTION has succeeded is made once more, as the retry in upstream's `GetConnection`; one that breaks at a `SET` is an error, as there. The second attempt, and the replacement of a cached
connection that turned out to be dead, are waited for one after the other.

**Panics** in the goroutine are handed to the session and raised there; they would end the server otherwise.

**One server.** An async scan, or an estimate, of a single server connects in a goroutine as well, and is waited for at once. The statements are the same.

**Tests.** `connection_connect_test.go`: three servers that answer only when all have been asked; COMMIT, ABORT and cancel with a connection that waits or is made and not processed, where the server must see it closed; breaks at
START TRANSACTION and at `SET`; the text of a refusal; a changed mapping; the check of the password before any packet; a panic; connections of an earlier statement or a subtransaction; a refused START TRANSACTION or SAVEPOINT; a connection that dies at the abort. `TestPort_PostgresFdwConnects` runs statements over four servers, of which some refuse or have no
mapping or no table, with and without remote estimates, on goopg and on PostgreSQL: the same error, the same connections left, and no packet to the servers of pruned partitions; also below savepoints and for cursors.

## 10c. One member of a UNION ALL left (S-14)

PostgreSQL gives each member of a simple UNION ALL the pathkeys of the query (`set_append_rel_pathlist`) and removes an Append over one child, so
`SELECT ... FROM (SELECT * FROM t1 UNION ALL SELECT * FROM t2 WHERE false) o ORDER BY x` lets the server of `t1` sort. goopg plans the member before the
order is known. The query above therefore plans the scan again with its own pathkeys (`addOnlyMemberPaths`) and adds the sorted paths to the relation; the
costs decide.

- Only simple members (`is_safe_append_member`: a plain table and its columns). One with expressions or a WHERE of its own keeps its local Sort, as in
  PostgreSQL. Conditions of the query above are sent.
- Both paths cost what the scan costs, since PostgreSQL gives an Append over one child the cost of the child.
- Not done: ORDER BY of the set operation itself (`SELECT ... UNION ALL SELECT ... WHERE false ORDER BY x`) sorts here, where PostgreSQL's
  `flatten_simple_union_all` lets the server sort; and with `use_remote_estimate` the orders of merge joins are not asked for.
- Such a member is not joined with other tables on its server, because PostgreSQL does not do it: the member is not a base relation of the query.
- The names of the columns are those of the UNION ALL, and the order is given in them; the server gets those of the member.

## 11. goopg as a shard (S-14)

A coordinator reads a shard with `DECLARE`, then `FETCH` 100 or more rows at a time. Only the FETCH is asynchronous, so what a shard does at DECLARE
adds up over the shards.

- **DECLARE** plans, locks, checks permissions, keeps the snapshot and begins the foreign scans (`BeginForeignScans`). The first FETCH or MOVE opens
  the plan (`cursorPortal.open`), because `Open` of a goopg operator does work that `ExecInitNode` leaves to `ExecProcNode`: hash tables, sorts, aggregates.
  A cursor WITH HOLD that was not read yet is opened by the COMMIT.
- **Memory** (`cursorEntry.dropPassed`). A cursor with NO SCROLL keeps its current row. One that can scroll over a scan of a single local table without
  volatile functions and sublinks (`RepeatsRows`) keeps 10000 rows; sent back further, it runs the plan again under the snapshot of the DECLARE and
  keeps its rows from then on. PostgreSQL scans backwards instead. All other cursors keep every row they have returned.
- The scans below a cursor may return their own row (`BorrowRows`), since the cursor copies what it keeps.
- **Plan of a cursor** (`PlannerSettings.ForCursor`). It is planned for `cursor_tuple_fraction` of the rows, as in PostgreSQL, so a shard prefers index
  scans, merge joins and sorted aggregation. A `work_mem` of 512 MB, the default of goopg, then gives a nested loop with Memoize where 4 MB, the default
  of PostgreSQL, gives a hash join; PostgreSQL chooses the same with that setting. A subquery that is all of FROM
  is planned for the same part of its rows (`subqueryTupleFraction`), unless the query above it groups, sorts or joins; the arms of UNION ALL are planned for all rows, as in PostgreSQL.
  Checked on 2026-12-28 with one of 16 shards (18,702 orders, 74,275 lines) and the cursors for the joins of Q18, with and without `customer`: the same joins as PostgreSQL
  at 4 MB and at 512 MB, with costs up to 2% apart.
- **The grouped view** (`order_qty`). For its cursor both group in the order of the index, since the fraction applies to the subquery of the view too, with the same costs (0.42..5990.73 for the index
  scan, 2722.12 for the first row of a hashed grouping). All rows are read in the end: 348 million instructions in user mode in goopg, 348 million in PostgreSQL (a build with assertions), and 286 million
  in goopg with the hashed grouping, which `cursor_tuple_fraction = 1` on the shard gives.
- **Rows of a merge join.** Over sorted inputs it copies each row into the memory of a row it has released, and it builds the joined row in the same
  memory each time. A consumer that keeps the row must copy it, which is the rule for every slot.
- **Columns that nobody reads.** The probe of a nested loop decodes only what the join, its parent and its own condition read (`nliReadSets`), and a
  projection below another does not compute what that one leaves out (`deadTarget`). EXPLAIN ANALYZE and the extended protocol do the same.
- **Conditions on the page** (`pageQual`). A sequential scan evaluates the leading conditions that compare columns of integers, `numeric`, dates,
  timestamps and character strings with constants or each other (also a short IN list, IS NULL) on the bytes in the page, before it decodes the
  row. A value it cannot judge there (out of line, compressed, NaN, a wide `numeric`) leaves the row to the ordinary qual.

## 12. Placement compared with PostgreSQL as coordinator (S-6)

`placement.sql` and `routing.sql` run the same statements on goopg and on PostgreSQL over three shards behind proxies and compare answers and what each shard receives.

| Subject | Result |
|---|---|
| Hash of a key: each type with hash support, NaN, infinity, -0, NULL, empty strings, arrays and ranges, collations, domains, composites; up to ten keys; 300 values each, over 7 partitions | the same partition for each row. `oidvector` cannot be stored in a table by goopg |
| INSERT ... VALUES, INSERT ... SELECT, COPY into partitions with `batch_size` 1, 2, 3, 4 and 70000 (limited by the number of parameters) | the same statements, the same rows in each batch |
| What turns batches off: RETURNING, row triggers before or after, a view with a check, `batch_size` 1 or none | the same |
| Errors in the middle: found here, found by the shard, in a savepoint, in a block with EXCEPTION | the same message, the same batches before it, nothing left. For COPY see below |
| ON CONFLICT: DO NOTHING without a target is sent; with a target, or DO UPDATE, refused | the same |
| UPDATE of the key: local to shard, shard to local (stays), local to local, shard to shard (stays), no partition, key NULL, with FROM, with RETURNING old and new, with triggers that change or drop the row; MERGE | the same |
| ATTACH, DETACH, default partitions, partitions of partitions with other orders of columns | the same since DETACH CONCURRENTLY was repaired |
| Defaults, serial and identity columns, generated columns of the parent and of the partition | those of the partition's definition here, never of the shard's table; the same |
| Prepared statements, between whose executions a partition or `batch_size` changes | the same |

What differs:

- **The end of an INSERT in a WITH query.** goopg closes it, with its DEALLOCATE, when it has run; PostgreSQL at the end of the whole statement.

DETACH PARTITION ... CONCURRENTLY is refused in a transaction block and beside a default partition. A partition by LIST or RANGE gets a CHECK constraint that says what its bound said, unless its constraints imply that already
(`DetachAddConstraintIfNeeded`). The other way round, ATTACH scans no table whose constraints imply the bound, and a new partition does not scan the default partition if the constraints of that one exclude the rows. The proof is
weak implication (`predtest.go`): a CHECK that is NULL lets a row pass, so `k > 3` does not prove `k IS NOT NULL`.

## 13. COPY writes a page at a time (S-19)

**PostgreSQL 18.** `CopyFrom` keeps up to 1000 rows or 65535 bytes of input over all target relations (`CopyMultiInsertInfo`) and writes each relation's rows with `heap_multi_insert`: one lock of the page and one
XLOG_HEAP2_MULTI_INSERT record for all rows that go to it. Only COPY and the catalogs do so. `INSERT ... SELECT`, `CREATE TABLE AS`, `REFRESH MATERIALIZED VIEW` and table rewrites insert row by row
(`table_tuple_insert` in `createas.c`, `matview.c`, `tablecmds.c`), one record per row; goopg already does the same and stays so.

**goopg before.** COPY into one table batches as PostgreSQL does and chooses the same pages (`bulk_insert.go`), but locks the page and writes a record for each row. COPY into a partitioned table writes local rows one by one,
and keeps the rows of foreign partitions apart (`foreignRouter.hold`), so of two errors another one was found first. Redo and logical decoding of the record exist, since a data directory or WAL of PostgreSQL has it:
`replayDecodedXLogHeapMultiInsert`, `Decoder.applyMultiInsert`.

**The heap.** `heapMultiInsert(ctx, rel, tuples, bs)` is the loop of `heap_multi_insert`: count the pages that the rest needs, get a page for the next tuple (`bulkInsertState.getBuffer`, unchanged), and under one content lock
put that tuple and as many of the following as leave the fillfactor's reserve; the first tuple of a new page goes in without regard to the reserve. Then set each `t_ctid`, write one record and clear the page's bits in the
visibility map. The record says whether the bits were set, so they are cleared after it, under the same lock. If the record cannot be written, the page's header and line pointers are put back, so that no tuple stays without
WAL; the pages before it are logged. The free space map gets a page when the statement leaves it. An interrupt is looked for once per page. Without the hook (a pool of a test) the page is only marked dirty.

**The record.** `storage.LogHeapMultiInsertFunc(rel, blk, offsets, tuples, initPage, last, images...)`, encoded by `EncodeHeapMultiInsertPG`:

- main data `xl_heap_multi_insert`: flags, count, and the offsets unless the page was empty (XLOG_HEAP_INIT_PAGE, no page image then);
- block 0: for each tuple, aligned to two bytes, `xl_multi_insert_tuple` and the tuple after its fixed header. All tuples have the same xmin, the xid of the record: a batch never spans two subtransactions;
- XLH_INSERT_ALL_VISIBLE_CLEARED as for a single insert, XLH_INSERT_LAST_IN_MULTI in the last record of a call, XLH_INSERT_CONTAINS_NEW_TUPLE when the table is decoded (the single insert of goopg sets it always). A page image replaces the tuples unless they are decoded.
- No replication origin and no XLOG_HEAP2_NEW_CID, as for the other records of goopg.
- `RecordKindHeapMultiInsert` (28) is a format that goopg wrote before it had PostgreSQL's records; nothing writes it.
- A relation without WAL (unlogged, or created in this transaction at `wal_level = minimal`) writes none, as before (`relSkipsWAL`).

goopg accepts FREEZE and ignores it, so XLH_INSERT_ALL_FROZEN_SET is not written.

**The buffers.** `copyBuffers` is `CopyMultiInsertInfo`: a list of buffers, one per relation that got a row, in the order of the first row; each has the rows, their line numbers and, for a local table, its own `bulkInsertState`.
All are written, in the order of the list, when together they have 1000 rows or 65535 bytes; more than 32 are then trimmed from the front; the one in use moves to the end instead. A buffer for a foreign partition sends its rows in batches of
`batch_size`. `foreignRouter` keeps its own queue for INSERT and UPDATE only.

- Not buffered at all (CIM_SINGLE): a BEFORE ROW or INSTEAD OF trigger for INSERT on the target, a volatile default for a column not in the list, a volatile WHERE, a foreign target without batches, a partitioned target
  with a transition table.
- Not buffered for one partition: it has a BEFORE ROW trigger, or is foreign without batches. A row for it first writes all buffers, since the trigger may look for the earlier rows.
- After the heap, row by row: unique checks and index entries, then the queue of AFTER ROW events. So these, and the errors of indexes, come when the buffer is written; NOT NULL, CHECK and the bound are checked before the
  row goes into it.
- The CONTEXT line names the row of an index error; for the heap itself the last line read, without its text; for a foreign partition only the relation. The relation is always the one that COPY names. The rows are counted when a buffer is written; for a foreign partition those that
  the wrapper reports.

**Checks of a row for a partition.** The DETAIL "Failing row contains" shows the columns of the table that the statement names, in its order (`ExecConstraints`), also for INSERT, UPDATE and MERGE; goopg showed the partition's.
And `INSERT ... ON CONFLICT` checks NOT NULL, CHECK and the bound before it looks for a conflict; goopg checked only the rows without one.

**Serializable transactions.** COPY checked nothing: a serializable transaction that had read the table did not conflict with it. `heap_multi_insert` checks the relation before and after the inserts; goopg checks the
pages it wrote to when all are written, as INSERT does (`ssiRecordTupleInsert`), and the indexes that have no predicate locks on pages of their own (`ssiRecordIndexInserts`).

**Tests.** `copy_multi_insert.sql` and `failing_row_of_partition.sql` (output as in PostgreSQL); `TestPort_CopyMultiInsertWAL` (several COPY at once, rows undone, pages that were all-visible; `ctid` and contents on a standby of
either kind and after a crash, index-only scans, `pg_waldump`, the decoder of goopg with out-of-line values and that of PostgreSQL); `TestPort_CopySerializable`; `TestHeapMultiInsertRecord` (the record).

**Result.** 400000 rows like `lineitem` (49 MB of text, 59 MB of heap) from a file on the server: time on a loaded host, user instructions, WAL. The `ctid`s are PostgreSQL's.

| | PostgreSQL | goopg before | goopg now |
|---|---|---|---|
| one table | 1.6 s, 9.1 G, 50 MB | 2.9 s, 14.0 G, 68 MB | 1.9 s, 11.1 G, 50 MB |
| with a primary key of three columns | 2.8 s, 14.0 G, 89 MB | 8.2 s, 43.8 G, 107 MB | 7.2 s, 40.8 G, 89 MB |
| 8 hash partitions | 1.7 s, 9.2 G, 50 MB | 4.0 s, 18 to 20 G, 68 MB | 2.8 s, 15.0 G, 50 MB |

What is left is the index: for each row goopg looks up the table's indexes, opens each, builds the key for the unique check and again for the entry, and descends for both; PostgreSQL opens the indexes once and checks and
inserts in one descent (`_bt_doinsert`). A `numeric` whose text has another scale than the column (`17` for `numeric(15,2)`) is converted with `math/big`.
