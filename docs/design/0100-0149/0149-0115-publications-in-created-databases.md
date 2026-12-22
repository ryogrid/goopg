# M0149-0115 — publications in created databases

Status: done (2026-12-15). Catalog correctness and durability (S2), not plan-parity work. No planner change.

## The reported defect

A publication made in a database from `CREATE DATABASE` was gone after a restart, and a subscription to it stopped replicating. M0146-0160
removed the cause: publication rows are written to, and reloaded from, the catalogs of their own database. This task proved that for every
form of publication and for replication itself, and fixed what the proof uncovered.

`TestPort_PublicationInCreatedDatabaseSurvivesRestart` runs with a PG 18.3 publisher (the oracle) and a goopg publisher, both with a goopg
subscriber. It covers column lists, row filters, `FOR TABLES IN SCHEMA`, `FOR ALL TABLES`, publish options, `ADD` / `DROP TABLE`, `RENAME` and
`OWNER TO`. After a publisher restart, a subscriber restart and a publisher crash it compares the catalogs, the `pg_dump` output and the
replicated rows. A publication of the same name in `postgres` must stay separate.

## What the test uncovered

| defect | before | now |
|---|---|---|
| `pg_publication_rel`, `pg_publication_namespace`, `pg_publication_tables` | listed the publications of every database | list the connection's database |
| `pg_publication_rel.prrelid`, `prattrs` in a created database | looked up in the default database, so empty or the OID of another table | looked up in the publication's database |
| row OIDs of both member catalogs | empty, so `pg_dump` took all members for one object: with two members the assert build aborts | the OIDs stored in the catalog heaps |
| `pg_publication.pubviaroot` | always `f` | the publication's setting |
| `pg_publication_tables.attnames` | empty `text` | `name[]` of the published columns, as in `system_views.sql` |
| `pg_publication_tables.rowfilter` without a filter | empty string | NULL |

Together the first three meant that `pg_dump` of a created database lost its publications' tables.

## How

`executor.PublicationViewRows` builds the three views for one database. A scan calls it with the connection's database. The views' own
`VirtualRows` in `internal/initdb` call it with the default database, for callers without a connection. `pg_publication_tables` and
`pg_get_publication_tables` now share `publishedRelations`, as PG's view is defined over that function.

`catalog.Publication` holds the member rows' OIDs (`TableRowOIDs`, `SchemaRowOIDs`). The executor records them when it writes the heap rows and the
startup reload reads them back.

## Not covered

- Publication members are held by name, so a renamed or moved table or schema drops out of its publication until a restart (M0150-0046).
- INSERT into a partitioned table fails in a created database (M0150-0001); the test writes to the partition itself.
- `pubowner` is typed `text` (M0150-0005).
