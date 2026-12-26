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

## Demo: Q18 on one machine and on two

`demo_q18.sh` shows that a second machine makes Q18 faster. It needs PostgreSQL 18 with `postgres_fdw` on the other machine and a user there who
can create a database, and a database with the TPC-H tables to copy from (`SOURCE`, only read). Everything else it makes itself: a PostgreSQL
server and a goopg coordinator on this machine, in `tmp/sharding-demo`, and the database `tpch_demo` on the other one. PostgreSQL is built from
`./postgres` without assertions; set `PGBIN` to use another one.

```bash
export REMOTE=192.168.3.15:5432 REMOTE_USER=me REMOTE_PASSWORD=...   # or the password in ~/.pgpass
bench/sharding/demo_q18.sh all      # about 5 minutes; every step can be called alone: start load calibrate setup plans run
bench/sharding/demo_q18.sh run      # the times again
bench/sharding/demo_q18.sh drop     # the servers, their data and the database on the other machine
```

- **Partitions.** `orders` and `lineitem` have 16 hash partitions, each with a server definition, so a connection and a process, of its own.
- **The split** follows from a measurement (`calibrate`): the query of one partition runs with as many clients at a time as a machine would get
  partitions, on both machines, for each split. The round trips to the other machine are added. The split with the smallest time of the slower
  machine is taken; `REMOTE_PARTS` sets another one.
- **The plans** (`plans`) are those of PostgreSQL alone, of the coordinator with one machine and with two, and of one partition on each machine.
- **The query** of the coordinator is a second form of Q18, see below. `run` also takes PostgreSQL on this machine alone, with parallel query, for
  both forms, and stops if any of them gives other rows.
- **Settings**: `async_capable` and `parallel_commit` on all servers, `enable_partitionwise_join` and `enable_partitionwise_aggregate` for the
  session. `fdw_tuple_cost` is high instead of `use_remote_estimate`, whose EXPLAINs took 0.35 s over the network for each planning.

One run at scale factor 1, a Ryzen 7 5700X with 16 threads and an Apple computer over a network with 4 ms per round trip. The split was 6 + 10.
**The Ryzen was busy with other work (load 40), which favours the second machine**; on an idle one expect less from it.

| milliseconds, 15 runs | median | min | max |
|---|---|---|---|
| PostgreSQL alone, Q18 as in the specification | 1343 | 789 | 1955 |
| PostgreSQL alone, the query of the coordinator | 1365 | 868 | 1787 |
| coordinator, one machine | 817 | 479 | 1103 |
| coordinator, two machines | 536 | 329 | 1068 |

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
are one run, the last three another with an older goopg; compare within a run. The rows were equal everywhere.

| | Q18 | Q18 by `order_qty` | Q12 | Q12 with CTE |
|---|---|---|---|---|
| one PostgreSQL, not partitioned | 1264 | | 181 | 155 |
| 3 PostgreSQL shards, PostgreSQL / goopg coordinator | 3582 / 1967 | 399 / 282 | 525 / 513 | 176 / 212 |
| 3 goopg shards, goopg coordinator | 1402 | 372 | 196 | 155 |
| one PostgreSQL, not partitioned | 1135 | | 155 | 163 |
| 3 shards of 1 partition, PostgreSQL / goopg coordinator | 3103 / 2384 | 302 / 314 | 478 / 482 | 207 / 226 |
| 3 shards of 3 partitions, PostgreSQL / goopg coordinator | 2108 / 1905 | 241 / 235 | 608 / 630 | 182 / 201 |

Loading 1.2 million rows of `lineitem` through goopg took
about as long into goopg shards as into PostgreSQL shards (102 s and 106 s, one run each); the indexes took 19 s and 9 s.

## The plan on a shard

`postgres_fdw` reads through a cursor, and a cursor is planned for the first `cursor_tuple_fraction` (0.1) of its rows, by PostgreSQL and by goopg. With
goopg's default `work_mem` of 512 MB the join of Q18 then becomes a nested loop with Memoize, with PostgreSQL's 4 MB a hash join, which is
faster for all rows. PostgreSQL with 512 MB chooses the nested loop too.

The coordinator can give the sessions on the shards other settings without touching the shards, by the server option `options` of libpq:
`SHARD_OPTIONS="-c work_mem=4MB"` for `setup` or `attach`, or `ALTER SERVER ... OPTIONS (ADD options '-c work_mem=4MB')`.

**These settings are for goopg shards only. PostgreSQL shards get slower with `cursor_tuple_fraction=1`, and have 4 MB already.**

Instructions (thousand millions, user mode) of all 3 shards together, scale factor 0.2, PostgreSQL as coordinator. The rows were equal everywhere.
The machine was too busy for times that could tell the settings apart.

| shards | settings | Q18 | Q18 by `order_qty` | Q12 | Q12 with CTE |
|---|---|---|---|---|---|
| goopg | default | 33.5 | 8.9 | 3.3 | 2.4 |
| goopg | `work_mem=4MB` | 23.5 | 8.9 | 3.3 | 2.4 |
| goopg | `cursor_tuple_fraction=1` | 19.7 | 5.9 | 3.3 | 3.3 |
| PostgreSQL | default | 20.5 | 6.7 | 3.7 | 3.5 |
| PostgreSQL | `cursor_tuple_fraction=1` | 25.6 | 11.1 | 3.7 | 3.7 |

For goopg shards `work_mem=4MB` costs none of the four queries anything; `cursor_tuple_fraction=1` is best for Q18 and worse for Q12 with the CTE.

# All 22 queries of TPC-H

`tpch_all.sh` puts all eight tables over the shards: `orders` and `lineitem` partitioned by the hash or by ranges of the order key, `part` and
`partsupp` by the part key, `customer` by its key. `supplier`, `nation` and `region` are not partitioned: they are foreign tables of the first
shard, or with `SMALL=local` tables of the coordinator. The queries are in `all.sql`, with the parameters of the validation run of the
specification. The right answers come from one PostgreSQL server (`ONE`) with the same rows.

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

`PARTITIONWISE`, `REMOTE_ESTIMATE`, `BY`, `SMALL` and `QUERIES` choose variants; `tpch_all.sh` without an argument lists all settings.
`BY` and `SMALL` have to be the same for `setup` and `attach`. What the first section says about databases, passwords, locale and `drop` holds here
too. Without remote estimates (`REMOTE_ESTIMATE=false`) Q20 and Q21
fetch row by row, also with PostgreSQL as coordinator: at scale factor 0.05 Q20 sends 360000 statements (80 s with PostgreSQL, 140 s with
goopg), and Q21 did not end within 400 s with either.

## What each query costs

`tpch_costs.sh` counts, for each query, the statements that the shards get, the rows that they send and the user instructions of the coordinator
and of the shards; times say little on a machine that does other work too.

```bash
export COORD=127.0.0.1:5533/postgres COORD_PID=1234 SHARD_PIDS="2345 2346"   # the server processes, on this machine
bench/sharding/tpch_costs.sh                                                 # SHARD_LOG=... counts the statements, see its usage
```

goopg \| PostgreSQL 18.3 in the same roles: coordinator and three shards on one server, scale factor 0.05, by hash, small tables foreign, remote
estimates, `fetch_size` 1000, partitionwise joins and aggregates on, no parallel workers on the coordinator. `work_mem` was 512 MB on all servers,
the default of goopg; PostgreSQL's 4 MB alone changes the plan of Q18. Instructions are in millions, the cheapest of 3 runs, and vary by about
10 % for goopg. The statements of goopg are those of a goopg coordinator over PostgreSQL shards. The PostgreSQL binary was built with assertions, so it is
faster in a normal build. The last column is the sum of the instructions of goopg divided by that of PostgreSQL.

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
