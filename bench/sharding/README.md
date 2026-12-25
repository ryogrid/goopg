# TPC-H joins over shards

`tpch_shards.sh` hash partitions `orders` and `lineitem` by the order key over one or more PostgreSQL servers, with `postgres_fdw`, and
shows the plans and rows of Q18, Q12 and Q4 (`queries.sql`). The coordinator can be goopg or PostgreSQL, so the two can be compared over the
same shards. It measures no times; some are in the last section.

```bash
export SOURCE=127.0.0.1:65432/tpch                                  # only read
export SHARDS="db1:5432/shard db2:5432/shard=2 db3:5432/shard"      # db2 gets two of the four partitions

COORD=127.0.0.1:5533/postgres bench/sharding/tpch_shards.sh setup   # tables, load, ANALYZE
COORD=127.0.0.1:5533/postgres bench/sharding/tpch_shards.sh plans > goopg.plans
COORD=127.0.0.1:5533/postgres bench/sharding/tpch_shards.sh rows  > goopg.rows

COORD=127.0.0.1:5532/postgres bench/sharding/tpch_shards.sh attach  # a PostgreSQL coordinator over the same shards
COORD=127.0.0.1:5532/postgres bench/sharding/tpch_shards.sh rows  | diff goopg.rows -
```

`tpch_shards.sh` without an argument lists the settings. For all partitions on one server give it the weight: `SHARDS="db1:5432/shard=4"`.

- **Databases** have to exist, and the user has to be a superuser of the coordinator (it makes the extension, and a user mapping without a
  password). All tables are in the schema `tpch_shards`. `setup` stops if that exists; `drop` removes it from the coordinator and all of
  `SHARDS`, with what is in it. A setup that fails half way is removed by `drop` too.
- **Passwords** come from `~/.pgpass` or `PGPASSFILE`, for `psql` and for the coordinator, which connects to the shards itself: its server
  process needs the file too. They are not written into a user mapping.
- **`initdb --locale=C`** for the coordinator and all shards. A sort by a text column is sent to the shards and their rows are merged, so all
  have to sort in the same way. With different locales rows can be in the wrong order and groups can come twice, without an error.
- **Size**: `MAXKEY` is the last `o_orderkey` to copy; 6000000 is scale factor 1, the default 300000 is 0.05. Keys are `numeric`, as HammerDB
  makes them. `customer` is not partitioned and lies on the first shard.

## What to expect

PostgreSQL 18.3 as coordinator, at scale factor 0.05:

| | sent to each shard | done by the coordinator |
|---|---|---|
| Q18 | `orders` join `lineitem`; the subquery with GROUP BY and HAVING | the join with the subquery and with `customer`; the outer GROUP BY |
| Q18 without `customer` | the subquery | the joins, a lookup in `lineitem` for each order found |
| Q12 | the join with its conditions | the GROUP BY |
| Q4 | the semijoin, as EXISTS | the GROUP BY |

- This is with `use_remote_estimate`, the default here. With `REMOTE_ESTIMATE=false` no join is sent by PostgreSQL either, only the subquery of Q18.
- The groups of Q12 and Q4 have rows on every shard, and `postgres_fdw` sends no partial aggregates, so the joined rows are fetched.
- goopg sends the same joins.

## Forms that leave more to the shards

As written, Q18 and Q12 are slower over shards than on one server, with PostgreSQL as coordinator too:

- **Q18** fetches the join of all orders with all their lines, to keep a few orders. `postgres_fdw` does not send a join with a grouped subquery.
- **Q12** reads one shard after the other. PostgreSQL scans foreign tables asynchronously below an Append, but not below a Merge Append and
  not below the Partial Aggregate of each partition, and its costs do not say that asynchronous scans overlap.
- A shard runs the query of `postgres_fdw` in a cursor, and that never uses parallel workers; one server alone does.

`queries.sql` has both queries in a second form. They use nothing but features of PostgreSQL and `postgres_fdw`:

- **A view on the shards for the grouped subquery.** `order_qty_N` is `SELECT l_orderkey, sum(l_quantity) AS qty ... GROUP BY l_orderkey`, and
  `order_qty` on the coordinator is partitioned like the other tables, over these views. The join with `orders` and `qty > 300` is then sent
  to each shard, and only the orders found come back.
- **`WITH ... AS MATERIALIZED` around the join.** It leaves the order and the groups out of the scans, so that they are an Append of
  asynchronous scans (`Async Foreign Scan`).
- **More partitions than machines.** One server definition is one connection, and its queries run one at a time. Several databases on a machine
  are several servers: `SHARDS="db1:5432/a db1:5432/b db2:5432/a db2:5432/b"`. Each partition then has its own process.

Milliseconds, the best of 3 or 4 runs in turns, scale factor 0.2, all servers on one machine that was busy with other work. The first three rows
are one run, the last three another; compare within a run. The rows were equal everywhere.

| | Q18 | Q18 by `order_qty` | Q12 | Q12 with CTE |
|---|---|---|---|---|
| one PostgreSQL, not partitioned | 1284 | | 233 | 270 |
| 3 PostgreSQL shards, PostgreSQL / goopg coordinator | 4187 / 3245 | 442 / 417 | 601 / 601 | 233 / 274 |
| 3 goopg shards, goopg coordinator | 3099 | 691 | 426 | 346 |
| one PostgreSQL, not partitioned | 1135 | | 155 | 163 |
| 3 shards of 1 partition, PostgreSQL / goopg coordinator | 3103 / 2384 | 302 / 314 | 478 / 482 | 207 / 226 |
| 3 shards of 3 partitions, PostgreSQL / goopg coordinator | 2108 / 1905 | 241 / 235 | 608 / 630 | 182 / 201 |

Shards on machines of their own have not been measured. The whole `setup` at this scale factor took 142 s with goopg shards and 121 s with PostgreSQL shards.

## The plan on a shard

`postgres_fdw` reads through a cursor, and a cursor is planned for the first `cursor_tuple_fraction` (0.1) of its rows, by PostgreSQL and by goopg. For Q18,
which reads all rows, this can be the wrong plan. The coordinator can change it without touching the shard, by the server option `options` of
libpq: `SHARD_OPTIONS="-c cursor_tuple_fraction=1"` for `setup` or `attach`, or `ALTER SERVER ... OPTIONS (ADD options '-c cursor_tuple_fraction=1')`.
Any other setting of the session, `work_mem` for example, can be given in the same way.

3 shards, scale factor 0.2, the fraction 0.1 / 1. Instructions (thousand millions, user mode) are those of all shards together, with PostgreSQL as
coordinator, and hardly vary. The milliseconds are the best of 6 runs with goopg as coordinator, on a busy machine, where differences below a third
mean little. `work_mem` is the default, 512 MB in goopg and 4 MB in PostgreSQL. The rows were equal everywhere.

| | Q18 | Q18 by `order_qty` | Q12 | Q12 with CTE |
|---|---|---|---|---|
| goopg shards, instructions | 39.0 / 23.9 | 9.4 / 6.9 | 3.7 / 3.7 | 2.4 / 3.6 |
| goopg shards, ms | 2132 / 1838 | 485 / 452 | 370 / 523 | 140 / 187 |
| PostgreSQL shards, instructions | 20.5 / 25.6 | 6.7 / 11.1 | 3.7 / 3.7 | 3.5 / 3.7 |
| PostgreSQL shards, ms | 1551 / 1672 | 392 / 575 | 476 / 538 | 187 / 233 |

The option helps Q18 on goopg shards only, and Q12 with the CTE gets slower. With PostgreSQL shards leave it out.
