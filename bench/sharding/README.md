# TPC-H joins over shards

`tpch_shards.sh` hash partitions `orders` and `lineitem` by the order key over one or more PostgreSQL servers, with `postgres_fdw`, and
shows the plans and rows of Q18, Q12 and Q4 (`queries.sql`). The coordinator can be goopg or PostgreSQL, so the two can be compared over the
same shards. It measures no times.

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
