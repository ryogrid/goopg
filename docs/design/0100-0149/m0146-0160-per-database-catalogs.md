# M0146-0160 — what is created in a database stays there over a restart

Status: done (2026-12-13). This is a correctness fix (S2, data loss), not plan-parity work. No planner change.

## The defect

In a database made by CREATE DATABASE, two things went wrong:

- **Sequences** were written to that database's catalogs, but startup read only the connecting database's (`postgres`). After a restart
  every sequence was gone, and an INSERT into a table with a serial column failed.
- **Collations, conversions, text search dictionaries and configurations, foreign-data wrappers, servers, user mappings, foreign tables,
  publications, operator classes and families, access methods, operators, casts, transforms and event triggers** were written to the
  catalogs of `postgres`, whatever the session's database was. After a restart they were gone from their own database and had turned up
  in `postgres`. A PostgreSQL standby read them in the wrong database from the start.

## What goopg does now

- Every catalog writer uses the session database's heap (`tableCatalogHeapDBOid`), as the pg_class and pg_type writers do. pg_depend
  and pg_aggregate rows follow.
- Every reload takes the database to read. `forEachCatalogDB` runs it for `postgres` and then for each database in pg_database, and the
  object is registered for that database. The kinds that startup reads before the database list exists get a second pass.
- A running goopg standby refreshes sequences and publications of every database. It did so for `postgres` only.
- `clusterWideObjectRel`: operators, casts, transforms and event triggers have one registry for the whole cluster, so a session can change
  one that another database's heap holds. The registry remembers the database of each row, and the change goes there.

Rows written by older binaries:

- pg_depend rows of sequences and operator classes are still read from `postgres` and deleted there. They are matched by OID.
- The other kinds had already moved to `postgres` after one restart of an older binary. They stay there, because the row does not say where
  it was created.

## Found on the way and fixed

- DROP SEQUENCE, and DROP TABLE of a table that owns a sequence, left the sequence's pg_class row behind. After a restart the
  relation was back without a definition (also in `postgres`).
- A sequence created `AS int` became a bigint sequence in pg_sequence. pg_sequences showed `int8` for `bigint` after a restart.
- ALTER FOREIGN DATA WRAPPER changed memory only.

## Not covered

- Triggers and comments (M0150-0033) and row-security policies (M0149-0122) are not stored at all, in any database.
- Two databases that define the same operator, cast, transform or event trigger still share one entry (M0150-0031).
- A database cloned with CREATE DATABASE ... TEMPLATE gets no catalog rows for the template's sequences and other objects (M0150-0032).
- A running goopg standby does not refresh the other kinds, and it misses renames and drops (M0150-0022).

## Verification

- `TestPort_PerDatabaseCatalogsSurviveRestart`: the same objects in three databases and none in a fourth; two restarts; ALTER and DROP after a
  restart; a running and a restarted goopg standby; a PG 18.3 standby that reads every row in the right database.
- By hand: a script with every kind of object, in a user database and in `postgres`, compared before and after two restarts.
- Regress, 24 cases on these objects: unchanged against the previous build.
