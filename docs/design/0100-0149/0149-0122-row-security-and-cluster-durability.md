# M0149-0122 — CLUSTER and row security survive a restart

Status: done (2026-12-15). Catalog durability (S2), not plan-parity work. No planner change.

## The defect

After a clean restart the clustering index, the row security flags and all policies were gone. `ALTER TABLE` and `CLUSTER` had written the flags to
`pg_class` and `pg_index`, but startup did not read them back; policies were never written at all. The apply worker decides by the flags whether it
may write into a table (`TargetPrivilegesCheck`, worker.c), so after a restart of the subscriber it wrote into tables it must refuse.

## Flags

`DecodePGClassPhysicalRow` and `DecodePGIndexPhysicalRow` read `relrowsecurity`, `relforcerowsecurity` and `indisclustered`, and startup restores them, as
it does `relreplident` (M0149-0080h).

## Policies

A policy is a `pg_policy` heap row with both indexes (`sys_pg_policy.go`). `CREATE POLICY` writes it and `DROP POLICY` deletes it. Every other change
goes through the pair that all per-table catalog rows use: `deleteCatalogRowsForOID` and `syncTableToCatalogHeap`. `reloadPoliciesFromHeap` puts
the policies back on their tables. A policy that cannot be read stops the startup: dropping an access rule silently would be worse.

### How an expression is stored

goopg keeps most expression columns as SQL text. `pg_policy` cannot: PG parses a table's policies whenever it opens the table
(`RelationBuildRowSecurity`), so text there would make the table unusable on a PG 18.3 standby. `nodes.EncodeTableQual` always writes a node tree:

| expression | stored as | on a PG standby |
|---|---|---|
| goopg can write it as PG does and read it back unchanged | PG's form | the policy is enforced |
| anything else (`IN` lists, subqueries, tables with array or domain columns) | `false AND '<SQL text>' IS NOT NULL` | the table opens, the policy lets no row through |

The second form fails closed, which is what a PG standby did before, when it saw the flag but no policy. goopg reads the text back from it.

A long expression is compressed in line, as `toast_tuple_try_compression` does. One that still does not fit a page is refused.

### Text as written

The deparser behind `pg_policy` (`formatExprForAttrdef`) does not cover every expression; for `IN` it printed a Go value, so `pg_dump` output was
broken. The parser now keeps the source text of `USING` and `WITH CHECK`. It is what the second form above stores, and what `pg_policy` shows when the
deparsed text does not parse back to itself.

## Also fixed

- `CLUSTER t USING i` failed outside the default database: the table was looked up in the default one.
- `DROP POLICY` changed the policy list in place, so a rollback could restore a damaged list.

## Tests

- `TestPort_RowSecurityAndClusterSurviveRestart`: two restarts, two databases, rollback, later changes, `pg_dump`, and what a PG 18.3 standby shows to whom.
- `TestPort_ApplyWorkerRefusesRowSecurityAfterRestart`, with a PG 18.3 subscriber as the oracle.
- `TestTableQualRoundTrip`.

## Not covered

- goopg itself does not enforce policies on scans (M0134-0163a).
- A policy does not follow a renamed column, and `COMMENT ON POLICY` is lost at a restart (M0150-0033).
- A rolled-back DDL statement makes catalog rows vanish on a PG standby (M0150-0047, found here).
