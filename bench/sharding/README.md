# TPC-H joins over shards

`tpch_shards.sh` hash-partitions `orders` and `lineitem` by the order key over one or more
shard servers, reached through `postgres_fdw`, and shows the plans and rows of Q18, Q12 and Q4
(`queries.sql`). A shard server and the coordinator can each be goopg or PostgreSQL, so the two
engines can be compared in either role over the same data. This script measures no times; some
are in the sections below.

## Terms: machines, instances, entries, partitions, connections

The diagrams in this file use these words in one fixed sense:

- A **machine** is a physical (or virtual) computer. Several server instances can run on one
  machine; putting partitions on one machine is not the same as putting them on several.
- A **server instance** is one running goopg or PostgreSQL postmaster, listening on one port.
  It holds one or more databases. Each client connection to it is served by its own backend
  process.
- A **SHARDS entry** is one item of the `SHARDS` list, written `host:port/database`, optionally
  followed by `=weight`. Each entry becomes exactly one `postgres_fdw` server definition on the
  coordinator, and therefore one FDW connection (one backend process on the shard instance) per
  coordinator session, no matter how many partitions that entry holds. Queries sent over that
  one connection run one at a time. The demo below is the exception: it gives every partition
  its own server definition, hence its own connection and backend.
- A **partition** is one part of a partitioned table. In hash partitioning it is one remainder
  class; in the range variant (`BY=range` in `tpch_all.sh`) it is one range of key values. The
  **modulus** `M` (hash partitioning) is the sum of all weights in `SHARDS` (a missing weight
  is 1). In hash partitioning, entries take contiguous blocks of remainders in list order: an
  entry of weight `w` holds the next `w` remainders. So
  `SHARDS="db1:5432/shard db2:5432/shard=2 db3:5432/shard"` has `M = 4`, with remainder 0 on
  `db1`, remainders 1 and 2 on `db2`, and remainder 3 on `db3`.
- The **coordinator** is the instance the user connects to. It holds only the catalog: the
  partitioned-table definitions, the foreign tables that are their partitions, and the server
  definitions. It holds no TPC-H rows itself (except the small tables in one variant of the
  all-22 setup, noted there).

### Which rows are co-located

In `tpch_shards.sh`, `orders` is partitioned by `hash(o_orderkey)` and `lineitem` by
`hash(l_orderkey)`, with the same modulus and the same remainder-to-entry mapping for both
tables. The keys are `numeric`, as HammerDB makes them. Placement is by the hash of the key
value, not by `key % M`: an order and its line items have the same key value, hence the same
hash, hence the same remainder, so they always land in the same partition on the same entry.
That is what lets a join on `o_orderkey = l_orderkey` be sent to each shard and done there,
partition by partition, instead of moving rows between shards. The per-shard view `order_qty`
(grouped by `l_orderkey`, see "Forms that leave more to the shards") is partitioned the same
way, so it is co-located with both.

`customer` is not partitioned in `tpch_shards.sh`. It lies on the first `SHARDS` entry
(unpartitioned, but only the customers who have an order with `o_orderkey <= MAXKEY` are
loaded, not the whole table) and is reached over that entry's one connection, shared with
that entry's partitions. A join with `customer` therefore cannot be done partition by
partition; how much of Q18 still reaches the shards is described under "What to expect".

## `tpch_shards.sh`: Q18, Q12 and Q4 over shards

```bash
export SOURCE=127.0.0.1:65432/tpch                                  # only read
export SHARDS="db1:5432/shard db2:5432/shard=2 db3:5432/shard"      # db2 gets two of the four partitions

COORD=127.0.0.1:5533/postgres bench/sharding/tpch_shards.sh setup   # tables, load, ANALYZE
COORD=127.0.0.1:5533/postgres bench/sharding/tpch_shards.sh plans > goopg.plans
COORD=127.0.0.1:5533/postgres bench/sharding/tpch_shards.sh rows  > goopg.rows

COORD=127.0.0.1:5532/postgres bench/sharding/tpch_shards.sh attach  # a PostgreSQL coordinator over the same shards
COORD=127.0.0.1:5532/postgres bench/sharding/tpch_shards.sh rows  | diff goopg.rows -
```

The example above is this arrangement. `db1`, `db2` and `db3` are three shard instances (the
example does not say whether they are on one machine or three); each can be goopg or
PostgreSQL. The two coordinators are alternatives over the same shards, used one at a time:
`setup` fills the shards through the goopg coordinator, then `attach` points a PostgreSQL
coordinator at the same shards so the rows can be compared.

```text
  psql (setup / plans / rows)
    |
    |----> coordinator: goopg      127.0.0.1:5533, db postgres   (catalog only)
    |        |  FDW connections, one per SHARDS entry:
    |        +-- entry 0 ----------> db1:5432/shard   remainder 0
    |        |                         orders_0, lineitem_0, order_qty_0 view,
    |        |                         + customer (unpartitioned subset, same connection)
    |        +-- entry 1 (weight 2) -> db2:5432/shard   remainders 1, 2
    |        |                         orders_1, lineitem_1, order_qty_1 view,
    |        |                         orders_2, lineitem_2, order_qty_2 view
    |        |                         (both remainders share this one connection)
    |        +-- entry 2 ----------> db3:5432/shard   remainder 3
    |                                  orders_3, lineitem_3, order_qty_3 view
    |
    |----> coordinator: PostgreSQL 127.0.0.1:5532, db postgres   (after attach;
    |        same three FDW connections to db1/db2/db3 as above)
    |
  SOURCE 127.0.0.1:65432/tpch  (read-only; psql COPYs rows out of it into the
                                coordinator during setup, which routes each row
                                to its partition; not used by plans/rows)
  Modulus M = 1 + 2 + 1 = 4.
```

`attach` requires the shards to be already filled by a `setup` with the **same** `SHARDS`
string (same entries, weights and order) and the same `SCHEMA`, and the schema must not already
exist on the new coordinator. It creates only the coordinator-side catalog and runs `ANALYZE`;
it copies no rows.

For all partitions on one server, give that entry the whole weight: `SHARDS="db1:5432/shard=4"`.
That is one entry, one server definition and one connection, holding all four remainders:

```text
  psql --> coordinator (goopg or PostgreSQL, catalog only)
             |
             +-- entry 0 (weight 4) --> db1:5432/shard
                                          remainders 0, 1, 2, 3 (M = 4):
                                          orders_0..3, lineitem_0..3,
                                          order_qty_0..3 views, + customer
                                          (all over this single FDW connection)
```

`tpch_shards.sh` without an argument lists the settings. Queries run in a session with
`enable_partitionwise_join` and `enable_partitionwise_aggregate` on and
`max_parallel_workers_per_gather = 0`, so the coordinator itself spawns no parallel workers;
parallelism comes from the shards. Each server definition is created with
`async_capable 'true'`, `use_remote_estimate` (default true, `REMOTE_ESTIMATE=false` turns it
off), `fetch_size '1000'` and `batch_size '1000'`.

- **Databases** have to exist beforehand, and the user has to be a superuser of the coordinator
  (it creates the `postgres_fdw` extension and a user mapping without a password). All tables
  are in one schema, `tpch_shards` by default, configurable with `SCHEMA` (the same name is
  used on the coordinator and on every shard). `setup` stops if that schema already exists;
  `drop` removes it from the coordinator and from all of `SHARDS`, with what is in it. A setup
  that fails half way is removed by `drop` too.
- **Passwords** come from `~/.pgpass` or `PGPASSFILE`, for `psql` and for the coordinator,
  which connects to the shards itself: its server process needs the file too. They are not
  written into a user mapping.
- **`initdb --locale=C`** for the coordinator and all shards. A sort by a text column is sent
  to the shards and their rows are merged, so all have to sort in the same way. With different
  locales rows can be in the wrong order and groups can come twice, without an error.
- **Size**: `MAXKEY` is the last `o_orderkey` to copy; 6000000 is scale factor 1, the default
  300000 is 0.05.

## Demo: Q18 on one machine and on two

`demo_q18.sh` shows that a second machine makes Q18 faster. On the other machine it needs
only a PostgreSQL server and a user there who can create a database: no `postgres_fdw` on
that machine (the extension is created on the coordinator, on this machine; the remote only
serves plain tables to the coordinator's FDW connections), and the script does not check the
remote server's version (it prints it). It also needs a database with the TPC-H tables to
copy from (`SOURCE`, only read). Everything else it makes itself: a PostgreSQL server and a
goopg coordinator on this machine, in `tmp/sharding-demo`, and the database `tpch_demo` on
the other one. The local PostgreSQL is built from `./postgres` without assertions; set
`PGBIN` to use another one (PostgreSQL 18 with `postgres_fdw`, per the script's usage). The
remote user's password comes from the `REMOTE_PASSWORD` environment variable, or from
`~/.pgpass` when that is not set.

```bash
export REMOTE=192.168.3.15:5432 REMOTE_USER=me REMOTE_PASSWORD=...   # or the password in ~/.pgpass
bench/sharding/demo_q18.sh all      # about 5 minutes; every step can be called alone: start load calibrate setup plans run
bench/sharding/demo_q18.sh run      # the times again
bench/sharding/demo_q18.sh drop     # the servers, their data and the database on the other machine
```

### What the demo builds

Unlike `tpch_shards.sh`, the demo gives **each partition its own server definition**, so each
partition has its own FDW connection and its own backend process on the shard instance. There
are 16 partitions (remainders 0-15, `M = 16`). The local PostgreSQL holds all 16 partitions
plus `customer`; the remote machine holds copies of only the partitions assigned to it. The
goopg coordinator holds two schemas over the same data: `one_machine` (all 16 partitions
point at the local PostgreSQL) and `two_machines` (the first partitions local, the rest
remote). In the measured run the split was 6 + 10: remainders 0-5 on the Ryzen, 6-15 on the
Apple machine.

```text
  Machine 1: Ryzen 7 5700X, 16 threads                    Machine 2: Apple computer
  +--------------------------------------------------+    +------------------------------+
  | PostgreSQL :5611, db postgres (no assertions)    |    | PostgreSQL (pre-existing),   |
  |   orders, lineitem (parent tables over the 16    |    |   db tpch_demo               |
  |     partitions below; for "PG alone" runs),      |    |   copies of the remote       |
  |   orders_0..15, lineitem_0..15 (all 16 parts.),  |    |   partitions only:           |
  |   order_qty_0..15 views, customer,               |    |   orders_6..15,              |
  |   order_qty (global view, for "PG alone" runs)   |    |   lineitem_6..15,            |
  |                                                  |    |   order_qty_6..15 views      |
  | goopg coordinator :5612, db postgres             |    |   (no customer, no           |
  |   schema one_machine:  16 foreign partitions,    |    |    coordinator, no           |
  |     all -> PostgreSQL :5611                      |    |    postgres_fdw needed)      |
  |   schema two_machines: remainders 0-5 -> :5611,  |    |                              |
  |     remainders 6-15 -> Apple tpch_demo           |--->|   (FDW connections over the  |
  |   32 server definitions (here_0..15, there_0..15)|    |    network, 4 ms round trip) |
  |   customer -> here_0 (local PostgreSQL)          |    +------------------------------+
  +--------------------------------------------------+
        ^   FDW connections: one per partition (16 in use
        |   per schema); psql/pgbench run on this machine
        |
  SOURCE (read-only TPC-H database; used only by load, to fill :5611)
```

- **Partitions.** `orders` and `lineitem` have 16 hash partitions, each with a server
  definition, so a connection and a process, of its own.
- **The split** follows from a measurement (`calibrate`): the query of one partition
  (partition 15, present on both machines) runs under `pgbench` on the Ryzen with as many
  clients at a time as a machine would get partitions, against both machines, for each split
  (each measurement is the best of 3 rounds, since other work disturbs). The round trips to
  the other machine are added (one per remote partition, since the coordinator opens its
  transactions one after another). The split with the smallest time of the slower machine is
  taken; the scan stops early once the remote side (its time plus the round trips) has been
  the slower side for two splits, since more remote partitions then only make it slower.
  `REMOTE_PARTS` sets another split.
- **The plans** (`plans`) are those of PostgreSQL alone, of the coordinator with one machine
  and with two, and of one partition on each machine.
- **The query** of the coordinator is a second form of Q18, see below. `run` also times
  PostgreSQL on this machine alone, with parallel query, for both forms. Row equality is
  compared on the final iteration of each configuration; earlier iterations are timed but
  their rows are not compared. `run` reports failure if the two-machine median is not faster
  than both the one-machine coordinator median and the faster PostgreSQL-alone median.
- **Settings**: `async_capable`, `parallel_commit` and `fdw_tuple_cost` are options of each
  server definition (not session settings); `enable_partitionwise_join` and
  `enable_partitionwise_aggregate` are set for the coordinator session. `fdw_tuple_cost` is
  high instead of `use_remote_estimate`, whose EXPLAINs took 0.35 s over the network for each
  planning. `fetch_size` is left at the `postgres_fdw` default of 100 here (not 1000 as in
  `tpch_shards.sh`). PostgreSQL alone runs with up to 16 parallel workers,
  `work_mem = 64MB`, `parallel_setup_cost = 0` and `min_parallel_table_scan_size = 0`; the
  shard sessions behind the coordinator keep the default `work_mem`.

### The four timed configurations

One run at scale factor 1, a Ryzen 7 5700X with 16 threads and an Apple computer over a network
with 4 ms per round trip. The split was 6 + 10. **The Ryzen was busy with other work (load
40), which favours the second machine**; on an idle one expect less from it.

```text
  (a) PostgreSQL alone, Q18 as in the specification
  Ryzen only; the Apple machine and the coordinator take no part.
  psql --> PostgreSQL :5611, db postgres
             orders / lineitem: 16 local partitions each, customer
             parallel query: up to 16 workers, work_mem 64MB,
             parallel_setup_cost 0, min_parallel_table_scan_size 0
```

```text
  (b) PostgreSQL alone, the coordinator's form of Q18
  Ryzen only; same instance as (a).
  psql --> PostgreSQL :5611, db postgres
             orders / lineitem: 16 local partitions each, customer,
             order_qty = one global view over all of lineitem
             (not partitioned here, unlike behind the coordinator)
             parallel query: up to 16 workers, work_mem 64MB,
             parallel_setup_cost 0, min_parallel_table_scan_size 0
```

```text
  (c) coordinator, one machine
  Ryzen only.
  psql --> goopg coordinator :5612, schema one_machine
             |-- 16 FDW connections (here_0..15)
             +--> PostgreSQL :5611: 16 backend processes,
                    remainders 0-15 (orders_r, lineitem_r,
                    order_qty_r view), customer via here_0
```

```text
  (d) coordinator, two machines
  psql (Ryzen) --> goopg coordinator :5612, schema two_machines
             |-- 6 FDW connections (here_0..5)
             |     --> PostgreSQL :5611 (Ryzen): remainders 0-5, customer
             +-- 10 FDW connections (there_6..15) -- network, 4 ms -->
                   PostgreSQL, db tpch_demo (Apple): remainders 6-15
```

| milliseconds, 15 runs | median | min | max |
|---|---|---|---|
| PostgreSQL alone, Q18 as in the specification | 1343 | 789 | 1955 |
| PostgreSQL alone, the query of the coordinator | 1365 | 868 | 1787 |
| coordinator, one machine | 817 | 479 | 1103 |
| coordinator, two machines | 536 | 329 | 1068 |

### Customer on both machines

In the form above, `customer` lies only on the Ryzen, so the coordinator itself joins the
orders found with `customer` (fetched through `here_0`, restricted to the custkeys found).
`customer` cannot be co-located with `orders`: `orders` is partitioned by `o_orderkey`, but
the join is on `o_custkey`. It can, however, be **replicated**: a full copy on both
PostgreSQL servers lets every shard finish the whole query for its partition, customer join
included, and the coordinator only merges. The `repl` subcommands of `demo_q18.sh` build and
measure that variant:

```bash
bench/sharding/demo_q18.sh repl   # calibrate_repl, setup_repl, plans_repl, run_repl
                                  # (assumes start and load have been done)
```

Each shard gets a view `q18_r`: `orders_r` joined with `order_qty_r` (`qty > 300`) and with
the local `customer`. The goopg coordinator is then catalog-only in the strictest sense:
schemas `one_machine_repl` and `two_machines_repl` hold nothing but `q18_parts`, a
partitioned foreign table over the sixteen `q18_r` views, and the query is a materialized
CTE over `q18_parts` that the coordinator merges, sorts and limits. `plans_repl` confirms
the shape: 16 of 16 `Async Foreign Scan` nodes, and in the sampled partitions (`q18_0`, `q18_15`)
the customer join is a primary-key index lookup.

```text
  coordinator, two machines, customer replicated (split 10 + 6)
  Ryzen                                              Apple
  psql --> goopg coordinator :5612                   PostgreSQL, db tpch_demo
             schema two_machines_repl                  q18_r views, r = 10-15
             q18_parts (catalog only:                  customer (full replica)
             partitioned foreign table
             over the q18_r views)
             |-- 10 FDW connections (here_0..9)
             |     --> PostgreSQL :5611 (Ryzen):
             |           q18_r views, r = 0-9,
             |           customer (original)
             +-- 6 FDW connections (there_10..15) -- network -->
                   q18_r views on the Apple machine,
                   each joining its local customer copy
             coordinator: merge, sort, limit only
```

Measured 2026-12-26 (evening, JST) at scale factor 1, with the Ryzen **idle** (load about
0.2 before the runs), so these times are not comparable with the table above, which was
taken at load 40. Calibration was redone with a probe over the new view (a cursor over
`q18_15`): round trip 3.7 ms, and the split chosen was **10 here + 6 there** (probe
slower-side times: 16+0: 175.3 ms, 10+6: 126.7 ms, 9+7: 138.4 ms, 8+8: 151.3 ms).

15 runs of each configuration, the four coordinator configurations in rotating order
(PostgreSQL alone in its own session); the rows were identical in every configuration
and every round (54 rows). Medians in milliseconds, with run 1 min–max in parentheses:

| configuration | run 1 | run 2 |
|---|---|---|
| PostgreSQL alone, Q18 as in the specification | 368 (353–396) | 371 |
| coordinator, one machine (customer here) | 200 (180–250) | 186 |
| coordinator, two machines 10+6 (customer here only) | 221 (195–287) | 223 |
| coordinator, one machine, view form (`q18_parts`) | 188 (174–278) | 187 |
| coordinator, two machines 10+6, customer on both | 221 (196–311) | 231 |

Other splits, medians of 15 runs: at 12+4, customer here only 179, customer on both 177,
one-machine view form 181, PostgreSQL alone 370; at 8+8, 261, 263, 179 and 375.

What this shows, plainly:

- **Replicating `customer` gains nothing measurable**: the difference is within the noise
  and changes sign between runs (221 vs 221 ms, then 231 vs 223 ms). It removes the
  coordinator-side customer join and the restricted fetch, but that was evidently not the
  cost; the per-partition `lineitem` aggregate, which replication does not change, is the
  likely dominant work.
- **On an idle Ryzen, the second machine does not pay at the calibrated 10+6 split**; a
  small remote share (12+4) is ahead of one machine within the noise, and 8+8 is much worse. The
  second machine helped in the earlier table because the Ryzen was busy (load 40).
- The calibration probe overestimates the remote share that pays: it chose 6 remote
  partitions, while 4 was the best tried. A likely reason (not proven) is that the probe
  hammers one partition with `pgbench` clients and does not include the coordinator's FDW
  transaction setup and fetch round trips of the real query.

## What to expect

PostgreSQL 18.3 as coordinator, at scale factor 0.05. The shard count and the machine layout
of that observation were not recorded; the diagram is the generic shape, with `N` entries:

```text
  psql --> coordinator: PostgreSQL 18.3 (catalog only)
             |-- entry 0 --> shard instance: remainder 0 (+ customer, unpartitioned subset)
             |-- entry 1 --> shard instance: remainder 1
             ...
             +-- entry N-1 -> shard instance: remainder N-1
           (drawn as if every entry has weight 1, so M = N and one remainder
            per entry; the weights were not recorded. One FDW connection
            per entry either way.)
```

| | sent to each shard | done by the coordinator |
|---|---|---|
| Q18 | `orders` join `lineitem`; the subquery with GROUP BY and HAVING | the join with the subquery and with `customer`; the outer GROUP BY |
| Q18 without `customer` | the subquery | the joins, a lookup in `lineitem` for each order found |
| Q12 | the join with its conditions | the GROUP BY |
| Q4 | the semijoin, as EXISTS | the GROUP BY |

- This is with `use_remote_estimate`, the default here. With `REMOTE_ESTIMATE=false` no join
  is sent by PostgreSQL either, only the subquery of Q18.
- The groups of Q12 and Q4 have rows on every shard, and `postgres_fdw` sends no partial
  aggregates, so the joined rows are fetched.
- goopg sends the same joins.

## Forms that leave more to the shards

As written, Q18 and Q12 are slower over shards than on one server, with PostgreSQL as
coordinator too:

- **Q18** fetches the join of all orders with all their lines, to keep a few orders.
  `postgres_fdw` does not send a join with a grouped subquery.
- **Q12** reads one shard after the other. PostgreSQL scans foreign tables asynchronously below
  an Append, but not below a Merge Append and not below the Partial Aggregate of each
  partition, and its costs do not say that asynchronous scans overlap.
- A shard runs the query of `postgres_fdw` in a cursor, and that never uses parallel workers;
  one server alone does.

`queries.sql` has both queries in a second form. They use nothing but features of PostgreSQL
and `postgres_fdw`:

- **A view on the shards for the grouped subquery.** `order_qty_N` is
  `SELECT l_orderkey, sum(l_quantity) AS qty ... GROUP BY l_orderkey`, and `order_qty` on the
  coordinator is partitioned like the other tables, over these views. The join with `orders`
  and `qty > 300` is then sent to each shard, and only the orders found come back.
- **`WITH ... AS MATERIALIZED` around the join.** It leaves the order and the groups out of
  the scans, so that they are an Append of asynchronous scans (`Async Foreign Scan`).
- **More partitions than machines.** One server definition is one connection, and its queries
  run one at a time. Several databases on one instance are several `SHARDS` entries, hence
  several server definitions, connections and backend processes, all sharing that one
  postmaster/instance: `SHARDS="db1:5432/a db1:5432/b db2:5432/a db2:5432/b"`. Each partition
  then has its own process.

Milliseconds, the best of 3 or 4 runs in turns, scale factor 0.2, all servers on one machine
that was busy with other work. The first three rows are one run, the last three another with an
older goopg; compare within a run. The rows were equal everywhere.

The configurations, row by row. Where a row gives two times, they are a PostgreSQL
coordinator and a goopg coordinator, in that order. For rows 2 and 3 the record does not say
how the 3 shards were grouped into `SHARDS` entries, whether the coordinator was a separate
instance, or whether both coordinators in row 2 stood over the same shards; their diagrams
show the presumed layout (one entry of weight 1 per shard, so `M = 3` and one partition per
entry, a separate coordinator instance, and in row 2 the same shards behind both
coordinators).

```text
  Row 1 and row 4 (one run each): one PostgreSQL, not partitioned
  psql --> PostgreSQL instance (the one busy machine)
             orders, lineitem, customer as plain tables
             (no coordinator, no FDW; whether parallel query was
              enabled for these runs was not recorded)
             Q18 by order_qty was not measured in this row.
```

```text
  Row 2: 3 PostgreSQL shards, PostgreSQL / goopg coordinator
  (presumed layout: M = 3, one partition per entry; not recorded)
  psql --> coordinator: PostgreSQL   --+
  psql --> coordinator: goopg        --+-- 3 FDW connections, one per entry
                                          |-- entry 0 -> PostgreSQL shard: r0 + customer
                                          |-- entry 1 -> PostgreSQL shard: r1
                                          +-- entry 2 -> PostgreSQL shard: r2
  (all servers on the one busy machine, as recorded; the entry
   grouping, separate coordinator instance and, in row 2, the same
   shards behind both coordinators are presumed, not recorded)
```

```text
  Row 3: 3 goopg shards, goopg coordinator
  (presumed layout: M = 3, one partition per entry; not recorded)
  psql --> coordinator: goopg -- 3 FDW connections, one per entry
                                  |-- entry 0 -> goopg shard: r0 + customer
                                  |-- entry 1 -> goopg shard: r1
                                  +-- entry 2 -> goopg shard: r2
  (all servers on the one busy machine, as recorded; the entry
   grouping, separate coordinator instance and, in row 2, the same
   shards behind both coordinators are presumed, not recorded)
```

```text
  Row 5: 3 shards of 1 partition, PostgreSQL / goopg coordinator (M = 3)
  psql --> coordinator: PostgreSQL   --+
  psql --> coordinator: goopg        --+-- 3 FDW connections, one per entry
                                          |-- entry 0 -> shard: r0 + customer
                                          |-- entry 1 -> shard: r1
                                          +-- entry 2 -> shard: r2
  Note: the shard engine of rows 5 and 6 was not recorded.
```

```text
  Row 6: 3 shards of 3 partitions (M = 9), PostgreSQL / goopg coordinator
  The record does not say how the 9 partitions were grouped into SHARDS
  entries, so the connection count is not known. The two readings:
  (i) 3 entries of weight 3 = 3 connections, each entry's 3 remainders
      sharing one connection and running one at a time:
  psql --> coordinator (PostgreSQL or goopg)
             |-- entry 0 (weight 3) -> shard: r0, r1, r2 + customer
             |-- entry 1 (weight 3) -> shard: r3, r4, r5
             +-- entry 2 (weight 3) -> shard: r6, r7, r8
  (ii) 9 entries (e.g. several databases per instance) = 9 connections,
      one per partition, so all 9 can run at once:
  psql --> coordinator (PostgreSQL or goopg)
             |-- entries 0-2 -> shard 1: r0 / r1 / r2 (+ customer on entry 0)
             |-- entries 3-5 -> shard 2: r3 / r4 / r5
             +-- entries 6-8 -> shard 3: r6 / r7 / r8
  Note: the shard engine of rows 5 and 6 was not recorded.
```

| | Q18 | Q18 by `order_qty` | Q12 | Q12 with CTE |
|---|---|---|---|---|
| one PostgreSQL, not partitioned | 1264 | | 181 | 155 |
| 3 PostgreSQL shards, PostgreSQL / goopg coordinator | 3582 / 1967 | 399 / 282 | 525 / 513 | 176 / 212 |
| 3 goopg shards, goopg coordinator | 1402 | 372 | 196 | 155 |
| one PostgreSQL, not partitioned | 1135 | | 155 | 163 |
| 3 shards of 1 partition, PostgreSQL / goopg coordinator | 3103 / 2384 | 302 / 314 | 478 / 482 | 207 / 226 |
| 3 shards of 3 partitions, PostgreSQL / goopg coordinator | 2108 / 1905 | 241 / 235 | 608 / 630 | 182 / 201 |

Loading 1.2 million rows of `lineitem` through a goopg coordinator took about as long into
goopg shards as into PostgreSQL shards (102 s and 106 s, one run each); the indexes took 19 s
and 9 s. (The load goes through the coordinator, which routes each row to its partition; the
index builds are DDL sent directly to each shard, not through the coordinator.)

## The plan on a shard

`postgres_fdw` reads through a cursor, and a cursor is planned for the first
`cursor_tuple_fraction` (0.1) of its rows, by PostgreSQL and by goopg. With goopg's default
`work_mem` of 512 MB the join of Q18 then becomes a nested loop with Memoize, with
PostgreSQL's 4 MB a hash join, which is faster for all rows. PostgreSQL with 512 MB chooses
the nested loop too.

The coordinator can give the sessions on the shards other settings without touching the
shards, by the server option `options` of libpq: `SHARD_OPTIONS="-c work_mem=4MB"` for `setup`
or `attach`, or `ALTER SERVER ... OPTIONS (ADD options '-c work_mem=4MB')`.

**These settings are for goopg shards only. PostgreSQL shards use more instructions with
`cursor_tuple_fraction=1` (see the table), and have 4 MB already.**

```text
  psql --> coordinator: PostgreSQL
             (its own instructions are not counted in the table)
             |-- entry 0 -> shard: its remainder(s) + customer
             |-- entry 1 -> shard: its remainder(s)
             +-- entry 2 -> shard: its remainder(s)
  (drawn as 3 entries; if every entry has weight 1, one remainder
   each -- the weights were not recorded)
  3 shards, scale factor 0.2. The partitions per shard and the machine
  layout were not recorded beyond "3 shards"; each row of the table
  changes only the shard engine and the shard-session settings.
```

Instructions (thousand millions, user mode) of all 3 shards together, scale factor 0.2,
PostgreSQL as coordinator. The rows were equal everywhere. The machine was too busy for times
that could tell the settings apart.

| shards | settings | Q18 | Q18 by `order_qty` | Q12 | Q12 with CTE |
|---|---|---|---|---|---|
| goopg | default | 33.5 | 8.9 | 3.3 | 2.4 |
| goopg | `work_mem=4MB` | 23.5 | 8.9 | 3.3 | 2.4 |
| goopg | `cursor_tuple_fraction=1` | 19.7 | 5.9 | 3.3 | 3.3 |
| PostgreSQL | default | 20.5 | 6.7 | 3.7 | 3.5 |
| PostgreSQL | `cursor_tuple_fraction=1` | 25.6 | 11.1 | 3.7 | 3.7 |

For goopg shards `work_mem=4MB` costs none of the four queries anything;
`cursor_tuple_fraction=1` is best for Q18 and worse for Q12 with the CTE.

# All 22 queries of TPC-H

`tpch_all.sh` puts all eight tables over the shards. Five are partitioned: `orders` by
`o_orderkey` and `lineitem` by `l_orderkey` (by hash, or by ranges of the order key with
`BY=range`), `part` by `p_partkey`, `partsupp` by `ps_partkey`, and `customer` by `c_custkey`.
`supplier`, `nation` and `region` are not partitioned and never replicated: they are foreign
tables of the first shard, or with `SMALL=local` plain tables of the coordinator. The queries
are in `all.sql`, with the parameters of the validation run of the specification. The right
answers come from one PostgreSQL server (`ONE`) with the same rows.

Co-location follows the keys: `orders` with `lineitem` (same order-key value), and `part` with
`partsupp` (same part-key value), land in the same partition (the same remainder, or with
`BY=range` the same key range for `orders`/`lineitem`). `customer` is partitioned by its
own key here, unlike in `tpch_shards.sh`, so a customer and their orders are in general on
different shards; joins between them cannot be done wholly on the shards. `BY=range` changes
only how `orders` and `lineitem` are split (contiguous key ranges instead of hash remainders);
the other three partitioned tables stay hash-partitioned.

```bash
export SOURCE=127.0.0.1:65432/tpch                                  # only read
export ONE=127.0.0.1:5532/one SHARDS="db1:5432/shard db2:5432/shard db3:5432/shard"
export SF=0.05                                                      # up to that of SOURCE

bench/sharding/tpch_all.sh one                                      # the one server
COORD=127.0.0.1:5533/postgres bench/sharding/tpch_all.sh setup      # shards and coordinator
COORD=127.0.0.1:5533/postgres bench/sharding/tpch_all.sh check      # "Q1 equal, (4 rows)" ..., or a diff and exit status 1

COORD=127.0.0.1:5533/postgres bench/sharding/tpch_all.sh plans > goopg.plans
COORD=127.0.0.1:5532/postgres bench/sharding/tpch_all.sh attach     # a PostgreSQL coordinator over the same shards
COORD=127.0.0.1:5532/postgres bench/sharding/tpch_all.sh plans | diff goopg.plans -
```

The example above, with three entries of weight 1 (`M = 3`):

```text
  Data chain:  SOURCE --(one: copy)--> ONE --(setup: copy via coordinator)--> shards
  SOURCE 127.0.0.1:65432/tpch   read-only, full TPC-H tables
  ONE    127.0.0.1:5532, db one     PostgreSQL: all 8 tables, plain;
                                    the reference answers for check

  psql --> coordinator: goopg 127.0.0.1:5533, db postgres (catalog only;
  |          with SMALL=local it also holds supplier/nation/region)
  |          |-- entry 0 -> db1:5432/shard  remainder 0 of orders, lineitem,
  |          |                              part, partsupp, customer;
  |          |                              + supplier, nation, region
  |          |                                (unless SMALL=local)
  |          |-- entry 1 -> db2:5432/shard  remainder 1 of the five tables
  |          +-- entry 2 -> db3:5432/shard  remainder 2 of the five tables
  |
  +----> coordinator: PostgreSQL 127.0.0.1:5532, db postgres (after attach)
           Same instance as ONE (:5532), different database. Same three
           FDW connections to db1/db2/db3. With SMALL=local, attach also
           needs ONE, to copy the small tables into this coordinator.
```

The `one` step scales `SOURCE` down when `SF` is smaller than `SOURCE_SF` (the scale factor
of `SOURCE`, 1 by default): it takes the first rows of each table (orders/lineitem up to the
`SF` order-key limit, and likewise for `part`, `customer` and `supplier`) and remaps keys
that would point outside the smaller set -- `orders.o_custkey` into the loaded customers, and
`lineitem`'s part/supplier keys and `partsupp`'s supplier keys into the loaded parts and
suppliers. With `SF` equal to `SOURCE_SF` the rows are copied as they are.

`PARTITIONWISE`, `REMOTE_ESTIMATE`, `BY`, `SMALL` and `QUERIES` choose variants; `tpch_all.sh`
without an argument lists all settings. `BY` and `SMALL` have to be the same for `setup` and
`attach`, as do `SHARDS` and `SCHEMA` (default `tpch_all` here); with `BY=range`, `SF` also
has to be the same, since the range bounds of `orders`/`lineitem` are derived from it. What
the first section says about databases, passwords, locale and `drop` holds here too. Without
remote estimates (`REMOTE_ESTIMATE=false`) Q20 and Q21 fetch row by row, also with PostgreSQL
as coordinator: at scale factor 0.05 Q20 sends 360000 statements (80 s with PostgreSQL, 140 s with goopg), and
Q21 did not end within 400 s with either.

## What each query costs

`tpch_costs.sh` counts, for each query, the statements that the shards get, the rows that they
send and the user instructions of the coordinator and of the shards; times say little on a
machine that does other work too.

```bash
export COORD=127.0.0.1:5533/postgres COORD_PID=1234 SHARD_PIDS="2345 2346"   # the server processes, on this machine
bench/sharding/tpch_costs.sh                                                 # SHARD_LOG=... counts the statements, see its usage
```

goopg \| PostgreSQL 18.3 in the same roles: coordinator and three shards on one machine, scale
factor 0.05, by hash, small tables foreign, remote estimates, `fetch_size` 1000, partitionwise
joins and aggregates on, no parallel workers on the coordinator. `work_mem` was 512 MB on all
servers, the default of goopg; it was set for the PostgreSQL side (not by `tpch_all.sh`),
whose 4 MB alone changes the plan of Q18. The PostgreSQL binary was built with assertions, so
it is faster in a normal build.

```text
  One machine. Left and right are two separate setups in the same roles;
  each table cell is "goopg | PostgreSQL 18.3". M = 3, SF 0.05, hash,
  small tables foreign (on entry 0), work_mem 512MB everywhere.
    goopg setup                    PostgreSQL 18.3 setup (assertions)
    psql -> goopg coordinator      psql -> PostgreSQL coordinator
              |-- entry 0            |-- entry 0
              |   -> goopg shard     |   -> PostgreSQL shard
              |      r0 + small      |      r0 + small tables
              |-- entry 1            |-- entry 1
              |   -> goopg shard r1  |   -> PostgreSQL shard r1
              +-- entry 2            +-- entry 2
                  -> goopg shard r2      -> PostgreSQL shard r2
  Statements column, goopg side: counted in a hybrid setup -- a
  goopg coordinator over PostgreSQL shards, from that server's log (log_statement = 'all'),
  counting statement/execute lines, cursor DECLARE/FETCH and EXPLAIN
  included, averaged over the runs.
```

How the numbers are taken: after a warmup run of each query, instructions are user-mode
`perf` counts (`instructions:u`) of the coordinator process and of the shard processes; the
cheapest of 3 runs by the sum of coordinator plus shards is kept, and the two are reported
from that run. Rows are summed from the `EXPLAIN ANALYZE` Foreign Scan nodes of the
coordinator's plan (actual rows times loops, plus rows removed by a local filter). Instructions
are in millions and vary by about 10 % for goopg. The last column is the sum of the
instructions of goopg divided by that of PostgreSQL.

| Q | statements | rows | coordinator | shards | goopg / PostgreSQL |
|---|---|---|---|---|---|
| 1 | 330 \| 330 | 295880 \| 295880 | 3202 \| 5988 | 3133 \| 2583 | 0.74 |
| 2 | 268 \| 340 | 40372 \| 40452 | 225 \| 371 | 349 \| 342 | 0.81 |
| 3 | 90 \| 90 | 9080 \| 9080 | 87 \| 137 | 2049 \| 1327 | 1.46 |
| 4 | 57 \| 57 | 2570 \| 2570 | 39 \| 20 | 936 \| 854 | 1.12 |
| 5 | 174 \| 178 | 53258 \| 53258 | 261 \| 501 | 2336 \| 1353 | 1.40 |
| 6 | 36 \| 36 | 5600 \| 5600 | 36 \| 59 | 429 \| 599 | 0.71 |
| 7 | 217 \| 217 | 92524 \| 92524 | 391 \| 1118 | 2495 \| 1893 | 0.96 |
| 8 | 242 \| 242 | 99674 \| 99674 | 440 \| 1259 | 2899 \| 1904 | 1.06 |
| 9 | 429 \| 433 | 302816 \| 302816 | 1956 \| 4391 | 4450 \| 3813 | 0.78 |
| 10 | 99 \| 99 | 13295 \| 13295 | 189 \| 249 | 402 \| 328 | 1.02 |
| 11 | 154 \| 164 | 80038 \| 80038 | 260 \| 690 | 507 \| 498 | 0.65 |
| 12 | 57 \| 57 | 1493 \| 1493 | 42 \| 21 | 676 \| 1046 | 0.67 |
| 13 | 132 \| 132 | 81424 \| 81424 | 395 \| 818 | 697 \| 491 | 0.83 |
| 14 | 69 \| 69 | 13801 \| 13801 | 91 \| 136 | 417 \| 604 | 0.69 |
| 15 | 69 \| 75 | 22775 \| 22279 | 207 \| 323 | 807 \| 1164 | 0.68 |
| 16 | 100 \| 100 | 41381 \| 41381 | 394 \| 485 | 376 \| 258 | 1.04 |
| 17 | 285 \| 3588 | 773 \| 11895 | 37 \| 117 | 108 \| 895 | 0.14 |
| 18 | 398 \| 410 | 307576 \| 307576 | 1241 \| 3862 | 5362 \| 5025 | 0.74 |
| 19 | 264 \| 264 | 35 \| 35 | 85 \| 24 | 316 \| 163 | 2.14 |
| 20 | 4440 \| 4440 | 1082 \| 1082 | 255 \| 62 | 2235 \| 1346 | 1.77 |
| 21 | 1515 \| 1527 | 281346 \| 281346 | 837 \| 2168 | 4322 \| 3336 | 0.94 |
| 22 | 2607 \| 2607 | 1221 \| 1218 | 123 \| 44 | 971 \| 661 | 1.55 |

- All 22 results are those of the one server.
- **Q17** is cheap because goopg keeps the results of a correlated subquery by its parameters, and so asks the shards once for each part.
- **Q19, Q20, Q22** send hundreds to thousands of short statements. A goopg shard needs about 1.5 to 2 times the instructions of PostgreSQL to
  parse, plan and start one, and a goopg coordinator about three to four times to send one.
- **Q3, Q5** join `orders` and `lineitem` on each shard in the order of the key, with both servers, because a cursor is planned for its first rows.
  For that join in Q3 a goopg shard needs 663 million instructions and PostgreSQL 424, of which 35 % are a check of the build with assertions
  (`verify_compact_attribute`). In goopg 71 % are the two index scans: 29 % decode columns, 16 % find the row version, 7 % read the index.

Times of four of them, in ms: the shortest and the median of 21 runs in a warm session, the servers taking turns, on a machine with other work
(load about 20 on 16 cores).

| Q | goopg | PostgreSQL |
|---|---|---|
| 3 | 107, 128 | 76, 89 |
| 5 | 132, 197 | 102, 149 |
| 12 | 65, 83 | 128, 141 |
| 18 | 342, 425 | 524, 800 |

## One machine, three ways: plain, partitioned, FDW shards

Measured 2026-12-26 (evening, JST). The demo above raises the question whether
partitioning alone, on one machine, makes queries faster than parallel query
on unpartitioned tables, and what the FDW form costs when the shards are
instances on the same machine. This section answers both for real PostgreSQL
18.3 (no goopg) at scale factor 1, all 22 queries in the form of the
specification (`all.sql`; Q11 with fraction 0.0001, Q15 with its `revenue0`
view), on the Ryzen 7 5700X (16 threads, 31 GB RAM, load about 0.19 at the
start, otherwise idle). Three configurations, same data, same query text,
same indexes (primary-key-equivalent unique indexes plus foreign-key
indexes), warm cache:

```text
  (A) plain: one PostgreSQL instance, unpartitioned tables
  psql --> PostgreSQL (shared_buffers 2 GB)
             orders, lineitem, customer, part, partsupp,
             supplier, nation, region (all plain tables)
             parallel query: up to 16 workers per gather,
             work_mem 64 MB, parallel_setup_cost 0,
             min_parallel_table_scan_size 0,
             min_parallel_index_scan_size 0
```

```text
  (B) partitioned: one PostgreSQL instance, hash partitions
  psql --> PostgreSQL (shared_buffers 2 GB, settings as in A, plus
             enable_partitionwise_join and
             enable_partitionwise_aggregate)
             orders_0..15, lineitem_0..15   (hash of the order key)
             part_0..15, partsupp_0..15     (hash of the part key)
             customer_0..15                 (hash of the customer key)
             supplier, nation, region       (plain, as in A)
             parallelism: parallel workers over the partitions
             (Parallel Append, partitionwise join/aggregate)
```

```text
  (C) FDW shards: 17 PostgreSQL instances on the one machine
  psql --> coordinator instance (shared_buffers 256 MB, catalog only,
             max_parallel_workers_per_gather 0, partitionwise on)
             |-- 16 FDW connections (async_capable,
             |     use_remote_estimate, fetch_size 1000)
             +--> shard instances 0..15 (shared_buffers 128 MB each)
                    shard r: orders_r, lineitem_r, part_r, partsupp_r
                             (partition r of each, hash as in B)
                             customer, supplier, nation, region
                             (full replica on every shard)
                    shard sessions: work_mem 64 MB (libpq options);
                    a cursor never uses parallel workers, so a shard
                    runs its part in one backend process
```

In C the coordinator sees, of each replicated `customer`, only the slice
that belongs to that shard (the foreign partition for remainder r), so the
rows are not duplicated; the join of `orders` with `customer` therefore
does not complete on the shard, and the replication buys nothing in this
shape. `supplier`, `nation` and `region` are replicated the same way.

How the numbers are taken: row equality first (A and B agree on all 22
queries; C agrees on the 19 it finished), then one warmup run and 5 rounds
with the configuration order rotated. The table gives medians of the
`EXPLAIN (ANALYZE, TIMING OFF)` execution time in milliseconds; planning
time is not included. A `statement_timeout` of 120 s capped every run.
Raw runs and plans are in `tmp/partbench-20261226/` (`results_abc.json`,
`plans_abc.txt`); an earlier A/B-only run of 5 rounds gave totals of 12529
and 12645 ms, so the A/B comparison reproduces.

| Q | A plain | B partitioned | C FDW shards | B/A | C/A |
|---|---:|---:|---:|---:|---:|
| 1 | 449.5 | 449.9 | 5629.8 | 1.00 | 12.5 |
| 2 | 270.5 | 801.2 | 5069.7 | 2.96 | 18.7 |
| 3 | 281.4 | 358.2 | >120000 | 1.27 | >426 |
| 4 | 86.0 | 91.7 | 674.8 | 1.07 | 7.8 |
| 5 | 172.2 | 265.0 | 14590.0 | 1.54 | 84.7 |
| 6 | 97.9 | 149.9 | 461.3 | 1.53 | 4.7 |
| 7 | 237.9 | 569.4 | 10471.0 | 2.39 | 44.0 |
| 8 | 106.9 | 406.5 | >120000 | 3.80 | >1122 |
| 9 | 1137.5 | 1382.8 | 11782.6 | 1.22 | 10.4 |
| 10 | 168.1 | 188.8 | 1078.2 | 1.12 | 6.4 |
| 11 | 132.6 | 75.2 | 747.6 | 0.57 | 5.6 |
| 12 | 148.0 | 209.4 | 787.9 | 1.42 | 5.3 |
| 13 | 1196.0 | 1070.6 | 2237.7 | 0.90 | 1.9 |
| 14 | 825.2 | 174.9 | 2048.4 | 0.21 | 2.5 |
| 15 | 277.0 | 367.4 | 1418.4 | 1.33 | 5.1 |
| 16 | 278.1 | 361.4 | 773.0 | 1.30 | 2.8 |
| 17 | 1384.0 | 1218.6 | 22003.6 | 0.88 | 15.9 |
| 18 | 4538.0 | 978.3 | >120000 | 0.22 | >26 |
| 19 | 21.4 | 33.7 | 217.0 | 1.57 | 10.1 |
| 20 | 301.9 | 406.3 | 37057.7 | 1.35 | 122.8 |
| 21 | 259.0 | 2850.8 | 9181.5 | 11.01 | 35.4 |
| 22 | 28.8 | 49.4 | 755.3 | 1.72 | 26.3 |
| total | 12397.7 | 12459.4 | 126985.5 (19 queries) | 1.005 | 17.0 (same 19) |

What this shows, plainly:

- **Partitioning on one machine is a wash in total** (B/A 1.005) and the
  per-query spread is the story. B wins by more than 10 % only on Q11, Q14,
  Q18 and Q17 (Q13 is borderline at 0.90); it loses by more than 10 % on 14
  queries. Q1, Q4 and Q10 are within noise.
- The big B wins are plan differences, not partitioning in general: in Q18
  the plain plan spills its partial aggregate to temp files, while the
  partitioned plan (Parallel Append, per-partition index scans) does not;
  Q14 is similar. The big B losses are also plan differences: Q21 (11x) is
  a planner misestimate -- a nested loop over the partitioned `supplier`
  with a join filter removing 41.92 million rows -- and Q8 (3.8x) and Q2
  (3.0x) follow.
- Partitioning did not unlock more parallelism: with 16 workers allowed,
  the planner actually launched at most 11 (A) and 9 (B); Q13 used no
  parallel workers in either configuration, Q20 none in B. Under these
  conditions partitioning widens the variance of plan choice more than it
  adds parallelism.
- **The FDW form loses every query on one machine**, closest on Q13 at 1.9x
  A. Q3, Q8 and Q18 did not finish within the 120 s cap. Q1 fetches 5.91
  million rows to the coordinator because the partial aggregate is not
  pushed down; Q17 and Q20 are pushdown failures of correlated and
  multi-level subqueries. There are no asynchronous scans under a Partial
  Aggregate or a Merge Append (Q4, Q6, Q12, Q13, Q14). Planning time,
  excluded above, adds a median of 45 to 150 ms per query in C, mostly the
  remote EXPLAINs of `use_remote_estimate`.
- So the specification form of the queries over FDW shards does not pay on
  one machine; the demo above is the contrast, where Q18 in the rewritten
  form that leaves the work to the shards beats PostgreSQL alone. The
  shape of the query decides, not the number of processes.

Caveats: scale factor 1 with everything in cache, and settings chosen to
favour parallel query (`parallel_setup_cost` 0, minimum parallel scan
sizes 0, partitionwise on). A larger scale factor, a cold cache, or
default settings can move individual queries either way; nothing here
says what a second machine would do.

# A goopg shard and a PostgreSQL shard in one cluster

`mixed.sh` makes four servers on this machine and compares them:

| port | server | used as |
|---|---|---|
| `PORT` (5614) | goopg | coordinator |
| `PORT + 1` | goopg | shard 1 |
| `PORT + 2` | PostgreSQL 18 | shard 2 |
| `PORT + 3` | PostgreSQL 18 | the same tables without shards, and a second coordinator over the same two shards |

```bash
export DATA=/var/tmp/mixed GOOPG=$PWD/bin/goopg PGBIN=/usr/lib/postgresql/18/bin
export PG_OPTIONS="-c fsync=off -c max_prepared_transactions=2"
bench/sharding/mixed.sh up
bench/sharding/mixed.sh sql                    # or: sql queries writes
bench/sharding/mixed.sh failures
SOURCE=127.0.0.1:5432/tpch SF=0.1 bench/sharding/mixed.sh tpch
bench/sharding/mixed.sh down
```

The scripts are in `internal/testport/testdata/fdwmixed`. Each runs behind both
coordinators, and also behind a PostgreSQL coordinator with two PostgreSQL shards, so
that a difference can be assigned: `NAME-goopg-shard` compares the shards behind the same
coordinator, `NAME-goopg-coordinator` the coordinators over the same shards. The complete
output is compared: rows, command tags, messages, and in `plans` the plans with the remote
statements. `failures` kills shard 1 and then shard 2 in a query, in a write, in a write in
a savepoint and at `COMMIT`, with `parallel_commit` off and on.
`TestPort_PostgresFdwMixedShards` runs `sql` and a part of `failures`.

## What a sharded table does not do, with either engine

- **An `UPDATE` of the partition key does not move a row to another shard.** `postgres_fdw`
  sends the `UPDATE` to the shard that has the row, and the row stays there. If the remote
  table has a `CHECK` constraint for its part of the keys, the statement fails; **without
  one the row is silently in the wrong partition**, and queries that prune partitions no
  longer find it. So give each remote table the `CHECK` constraint of its partition, and
  move a row with `DELETE` and `INSERT`:

  ```sql
  WITH d AS (DELETE FROM t WHERE k = 1 RETURNING *) INSERT INTO t SELECT 101, v FROM d;
  ```

- `COMMIT` is not atomic over the shards: there is no two-phase commit in `postgres_fdw`.
  If a shard is lost while the coordinator commits, the other one has committed or not,
  depending on which came first. That order is the one of `postgres_fdw_get_connections()`
  and follows from the OIDs of the user mappings.
- `FOR UPDATE NOWAIT` and `SKIP LOCKED` are not sent to a shard: the query waits.
- Two sessions that wait for each other on different shards are not seen as a deadlock by
  any server. Set a `lock_timeout` for the sessions on the shards:
  `ALTER SERVER s1 OPTIONS (ADD options '-c lock_timeout=3s')`.
- The order of text is that of the shard. A `MergeAppend` over shards needs the same
  collation everywhere: use a database locale that both engines have, for example `C`.

## Results of 2026-12-28

goopg 803017296 with P18-207, PostgreSQL 18.3 (built with assertions), all servers on one
machine, `work_mem` 4MB on all of them.

- `sql`: all outputs equal: 13 comparisons of queries, plans, types, writes, transactions
  and two sessions. `failures`: all 9 comparisons equal. One plan is not in the script,
  because goopg shows the sort key of a column with its own collation without `COLLATE "C"`.
- `tpch`: the 22 queries give the rows of the single server at SF 0.1 and at SF 1, behind
  both coordinators. This was compared before P18-207 and with goopg's default `work_mem`
  of 512MB on the goopg servers.
- P18-207 was found here: the width in the estimates of a goopg shard was too large, and a
  PostgreSQL coordinator planned Q13 and Q14 differently because of it. Q14 needed 90 G
  instructions on all servers together, and 14.7 G since.

Instructions of all servers together (10^9), one run:

| | single PostgreSQL | PostgreSQL over two PostgreSQL shards | PostgreSQL over both engines | goopg over both engines |
|---|---|---|---|---|
| Q12 | 23.0 | 19.1 | 17.6 | 17.6 |
| Q14 | 13.4 | 15.1 | 14.2 | 13.6 |
| Q18 | 80.7 | 191.1 | 200.6 | 139.0 |
| Q9 | not measured | 371.7 | 422.5 | 366.2 |
| Q9, `enable_nestloop = off` | not measured | 167.9 | 176.9 | 129.3 |

Seconds at SF 1, the better of two runs. The machine had a load of about 25 from other work
and its clock was not reliable, so only large differences mean something:

| | single PostgreSQL | PostgreSQL coordinator | goopg coordinator |
|---|---|---|---|
| Q1 | 6.2 | 16.8 | 13.2 |
| Q2 | 0.4 | 11.6 | 7.9 |
| Q3 | 2.2 | 2.1 | 1.9 |
| Q4 | 0.8 | 2.2 | 2.6 |
| Q5 | 1.2 | 2.3 | 2.6 |
| Q6 | 2.2 | 1.8 | 1.4 |
| Q7 | 1.7 | 4.6 | 4.0 |
| Q8 | 0.7 | 2.8 | 2.0 |
| Q10 | 3.1 | 3.9 | 4.0 |
| Q11 | 0.1 | 1.7 | 1.1 |
| Q12 | 2.7 | 1.9 | 1.8 |
| Q13 | 2.5 | 3.6 | 3.6 |
| Q14 | 2.5 | 1.8 | 1.6 |
| Q15 | 4.8 | 5.0 | 4.6 |
| Q16 | 1.1 | 2.4 | 2.3 |
| Q17 | 2.1 | 7.9 | 0.5 |
| Q18 | 8.7 | 13.9 | 9.5 |
| Q19 | 0.1 | 1.0 | 0.6 |
| Q20 | 0.2 | 14.1 | 11.7 |
| Q21 | 4.2 | 16.5 | 14.2 |
| Q22 | 0.2 | 6.6 | 5.3 |

**Q9** is slow over shards with either engine: about 5 minutes on each of the three
clusters, and 100 seconds on the single server in the one run made there. The join of
`lineitem` and `partsupp` is estimated at 165 to 206 rows and has very many more, and each
of them costs remote queries for its order. With `SET enable_nestloop = off` for this
query it took 16 to 28 seconds.
