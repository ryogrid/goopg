# REF-023: Autovacuum

Autovacuum runs `VACUUM` and `ANALYZE` by itself, in every database, where enough rows
have changed or where transaction ids are getting old. It follows `autovacuum.c`.

## Parts

| goopg | PostgreSQL |
|---|---|
| `internal/postmaster/autovacuum/launcher.go`: `Launcher` | `AutoVacLauncherMain`, `rebuild_database_list`, `do_start_worker` |
| `internal/executor/autovacuum.go`: `AutovacuumWorker`, `AutovacuumNeeds` | `do_autovacuum`, `relation_needs_vacanalyze` |
| `internal/executor/vacuum_relation.go`: `vacuumRelation` | `heap_vacuum_rel`; `VACUUM` uses it too |
| `internal/commands/vacuum/delay.go`: `Delay` | `vacuum_delay_point` |
| `internal/executor/pgstat_relations.go` | `pgstat_relation.c` |

## The launcher

- It keeps the databases that have statistics, that is, that a session has used, in a list
  and starts a worker for one of them so that each gets its turn within
  `autovacuum_naptime`.
- A database whose `datfrozenxid` or `datminmxid` is too old comes first, also if it has
  no statistics, and with `autovacuum = off`.
- At most `autovacuum_max_workers` workers run at a time. Several can work in one
  database, but not on the same table.
- The settings are read again after a reload.

## A worker

It goes through the tables, materialized views and catalogs of its database. The counters
of `pg_stat_all_tables` and `pg_class.reltuples` give the need:

| | when |
|---|---|
| `VACUUM` | dead rows > `autovacuum_vacuum_threshold` + `..._scale_factor` × reltuples, at most `autovacuum_vacuum_max_threshold` |
| `VACUUM` | inserted rows > `autovacuum_vacuum_insert_threshold` + `..._insert_scale_factor` × reltuples × share of pages that are not frozen |
| `VACUUM` against wraparound | `relfrozenxid` older than `autovacuum_freeze_max_age`, `relminmxid` older than `autovacuum_multixact_freeze_max_age` |
| `ANALYZE` | changed rows > `autovacuum_analyze_threshold` + `..._analyze_scale_factor` × reltuples |

The storage parameters `autovacuum_*` of a table replace the settings.
`autovacuum_enabled = off` does not turn off the `VACUUM` against wraparound.

The worker skips a table that somebody has locked, and gives up one that somebody else waits
for longer than `deadlock_timeout`, unless it works against wraparound.
`autovacuum_vacuum_cost_delay` and `..._cost_limit` slow it down; workers share the limit.
`log_autovacuum_min_duration` logs what was done, and `pg_stat_activity` shows the launcher
and the workers.

## Differences from PostgreSQL

- The launcher and the workers are goroutines, so `pg_terminate_backend` does not end them.
- A TOAST table is cleaned with its table and has no counters and settings of its own.
- Requests for BRIN summaries are not a task of the workers.
- Which database was cleaned last is not remembered over a restart.
