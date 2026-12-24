# Sharding with `postgres_fdw`

A table is divided over several servers: it is partitioned on one server, the
*coordinator*, and its partitions are foreign tables on the others, the *shards*.
Clients connect to the coordinator. The coordinator and each shard can be goopg or
PostgreSQL 18; what follows holds for both, also the limits.

Read [Using `postgres_fdw`](postgres-fdw.md) first for servers, options and
connections.

## Setting it up

The example has two tables that are often joined, on three shards. To try it on one
machine, use three databases of one server.

**1. On each shard**, the tables. The shards know nothing about each other.

```sql
CREATE TABLE orders (id bigint NOT NULL, customer int NOT NULL, placed date NOT NULL, amount numeric(10,2));
CREATE TABLE items  (order_id bigint NOT NULL, line int NOT NULL, sku int, qty int, price numeric(10,2));
CREATE UNIQUE INDEX ON orders (id);
CREATE UNIQUE INDEX ON items (order_id, line);
```

**2. On the coordinator**, one server and user mapping for each shard:

```sql
CREATE EXTENSION postgres_fdw;

CREATE SERVER s1 FOREIGN DATA WRAPPER postgres_fdw
    OPTIONS (host 'shard1.example.com', dbname 'shop',
             async_capable 'true', fetch_size '1000', batch_size '100',
             fdw_startup_cost '1000', fdw_tuple_cost '10');
CREATE USER MAPPING FOR CURRENT_USER SERVER s1 OPTIONS (user 'app', password 'app-secret');
-- the same for s2 and s3
```

**3. The partitioned tables** and their partitions:

```sql
CREATE TABLE orders (id bigint NOT NULL, customer int NOT NULL,
                     placed date NOT NULL DEFAULT CURRENT_DATE, amount numeric(10,2))
    PARTITION BY HASH (id);
CREATE TABLE items (order_id bigint NOT NULL, line int NOT NULL, sku int, qty int, price numeric(10,2))
    PARTITION BY HASH (order_id);

CREATE FOREIGN TABLE orders_1 PARTITION OF orders
    FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'orders');
CREATE FOREIGN TABLE items_1 PARTITION OF items
    FOR VALUES WITH (MODULUS 3, REMAINDER 0) SERVER s1 OPTIONS (table_name 'items');
-- REMAINDER 1 on s2 and REMAINDER 2 on s3
```

**4. Settings** of the coordinator, in `postgresql.conf` or with `ALTER DATABASE ... SET`.
Both are off by default, because they make planning slower:

```sql
SET enable_partitionwise_join = on;
SET enable_partitionwise_aggregate = on;
```

**5. Load the data** through the coordinator with `INSERT` or `COPY`, then collect
statistics:

```sql
ANALYZE orders;
ANALYZE items;
```

Repeat `ANALYZE` after large changes. Autovacuum never does it for foreign tables or for
tables that have them as partitions.

### Rules to keep

- **Write through the coordinator.** It alone computes where a row belongs. A shard
  accepts any row that is written to it directly, and a query for the key of a row on
  the wrong shard does not find it.
- **Partition tables that are joined by the join key**, with the same strategy, types and
  bounds, and put matching partitions on the same server.
- **Use the same collation, in the same version, on all servers** for text columns
  that are sorted, joined or used as range bounds. Otherwise results can be wrong. Columns
  without `COLLATE` have the collation of their database.
- **Declare defaults and sequences on the coordinator.** It sends every column of a new
  row, so the defaults of the shard's table never apply.
- **Unique indexes** can only exist on the shards. With the partition key among
  their columns they are unique over all shards, as long as every row is on its right shard.
- **Create columns, indexes and constraints on every shard yourself**; DDL is not
  passed on. A primary key or unique index on the parent is refused.

## Choosing hash, range or list

| Strategy | Use | Adding a shard |
|---|---|---|
| `HASH` | even load, queries by key | rows have to move, see [below](#adding-a-shard) |
| `RANGE` | time or number ranges, old data on slower servers | add a partition for the next range |
| `LIST` | tenants, regions | add a partition for the new values |

Partitions can be partitioned again, and local and foreign partitions can be mixed, for
example the current month on the coordinator and older ones on shards.

## What runs on the shards

`EXPLAIN (VERBOSE, COSTS OFF)` shows it. All plans below are from the example.

**A condition on the key** asks one shard:

```text
EXPLAIN (VERBOSE, COSTS OFF) SELECT * FROM orders WHERE id = 42;

 Foreign Scan on public.orders_1 orders
   Remote SQL: SELECT id, customer, placed, amount FROM public.orders WHERE ((id = 42))
```

`id IN (1, 2)`, `id = $1` in a prepared statement and `id = (SELECT ...)` also ask only the shards
that can have the rows. With `HASH` a condition must give every key column; with
`RANGE` also `<`, `>` and `BETWEEN` select partitions.

**Joins on the key** and **aggregates grouped by the key** are done by each shard:

```text
EXPLAIN (VERBOSE, COSTS OFF)
SELECT o.id, sum(i.qty * i.price) FROM orders o JOIN items i ON i.order_id = o.id
WHERE o.customer = 7 GROUP BY o.id;

 Append
   ->  Async Foreign Scan
         Relations: Aggregate on ((public.orders_1 o) INNER JOIN (public.items_1 i))
         Remote SQL: SELECT r1.id, sum((r2.qty * r2.price)) FROM (public.orders r1 INNER JOIN public.items r2 ON (((r1.id = r2.order_id)) AND ((r1.customer = 7)))) GROUP BY 1
   ->  Async Foreign Scan
         ...
```

**The rest is done by the coordinator** with rows from the shards:

| Statement | What happens |
|---|---|
| `GROUP BY customer`, `count(*)` without the key | conditions are sent; every matching row comes to the coordinator, one column if one is needed |
| `ORDER BY ... LIMIT 5` | each shard sorts; the coordinator merges and stops early. The `LIMIT` is not sent, so each shard sends up to `fetch_size` rows |
| `DISTINCT`, window functions, `GROUPING SETS` | on the coordinator |
| join on another column, or with a local table | on the coordinator, after the joins that shards can do |
| join of a few local rows with a sharded table on the key | with `use_remote_estimate`, one query with `WHERE id = $1` for each row, to the right shard |

Two ways to get more done by the shards:

- Aggregate by the key first: `SELECT sum(n) FROM (SELECT id, count(*) AS n FROM orders GROUP BY id) s`
  sends the inner query.
- Give a table that every query needs a copy on each shard, partitioned by the same key. Nothing
  tells the planner that a plain copy exists on all of them.

**Writes.** `INSERT` and `COPY` send each row to its shard, `batch_size` at a time (one at a time with
`RETURNING` or row triggers). `UPDATE` and `DELETE` on one table are one statement for each shard that can
have rows, if the shard can compute the conditions and values. With a join
the coordinator finds the rows and changes them one by one.

### Options that matter for speed

| Option | Advice |
|---|---|
| `async_capable 'true'` | reads all shards at the same time; without it one after another. It works directly below an `Append`, not below a `Merge Append` |
| `fetch_size` | more for large results, for example 1000 |
| `batch_size` | more for loading, for example 100 |
| `fdw_startup_cost`, `fdw_tuple_cost` | the defaults of 100 and 0.2 suit a very fast network. With higher values the planner sends more whole joins and aggregates |
| `use_remote_estimate 'true'` | plans with each shard's own costs, but asks every shard several times to plan one query |
| `parallel_commit`, `parallel_abort` | ends the transactions of all shards at the same time |

## Transactions

- `COMMIT` is sent to every shard before the coordinator commits. If a shard
  fails before the first of them has committed, everything is rolled back. **If one fails during
  `COMMIT`, the others can already have committed.** There is no two-phase commit.
- Each shard's snapshot is taken when a transaction first uses it. A query can therefore see
  a transaction of someone else on one shard and not yet on another.
- Transactions on the shards run at `REPEATABLE READ`, also when the coordinator's is `READ COMMITTED`.
  If another transaction changes the same row, the statement fails with 40001; repeat the transaction.
- Two transactions that wait for each other on different shards are not detected as a deadlock. Set a
  timeout for the shards, for example `ALTER SERVER s1 OPTIONS (ADD options '-c lock_timeout=10s')`.

## Limits

These are limits of PostgreSQL, which goopg keeps:

- **An `UPDATE` of the partition key does not move a row away from a shard.** The row
  stays where it is and is then on the wrong shard. Use `DELETE` and `INSERT`.
- No `MERGE` into the table, no `ON CONFLICT DO UPDATE` and no `ON CONFLICT` with a target.
- No primary, unique or foreign key over the whole table.
- Tables that share a server and a user mapping share a connection and are read in turn.
- `max_connections` of a shard must allow one connection for each session of the coordinator.

## Maintenance

**Rows on the wrong shard.** For each partition this must give 0. `OFFSET 0` makes the coordinator
compute the function, which needs its own table:

```sql
SELECT count(*) FROM (SELECT id FROM orders_1 OFFSET 0) s
WHERE NOT satisfies_hash_partition('orders'::regclass, 3, 0, id);
```

For range and list partitions, compare the key with the bounds instead.

<a id="adding-a-shard"></a>**Adding a shard.** With range and list, create the table on the new server and the foreign
table as a new partition. With hash, the number of partitions decides where rows are, so plan for
growth: create more partitions than servers, for example 32 on 4, several on each server with a
`table_name` of their own. To move one of them to a new server:

```sql
BEGIN;
LOCK TABLE orders;                    -- no reads and writes until COMMIT
CREATE FOREIGN TABLE orders_7_new (LIKE orders) SERVER s5 OPTIONS (table_name 'orders_7');
INSERT INTO orders_7_new SELECT * FROM orders_7;
ALTER TABLE orders DETACH PARTITION orders_7;
ALTER TABLE orders ATTACH PARTITION orders_7_new FOR VALUES WITH (MODULUS 32, REMAINDER 6);
COMMIT;
ANALYZE orders;
```

`ATTACH` does not check the rows of a foreign table. Sessions that write to the shard directly
are not stopped by the lock.

**A shard that does not answer** makes every statement fail that needs it. Statements for the keys of
other shards go on. `connect_timeout` limits the wait for a new connection. For a standby of the shard,
give the server several hosts: `host 'a,b', target_session_attrs 'read-write'`.

**Connections.** After a shard was restarted, the first use in a new transaction connects again by
itself. `postgres_fdw_get_connections()` lists the connections of the session.

## See also

- [Using `postgres_fdw`](postgres-fdw.md)
- [Design of sharding](../design/postgres-fdw/16-sharding.md): rules of the planner, failure points of
  transactions, and how it is tested
