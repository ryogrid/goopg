# P0-E32 — defaults of added columns survive a restart

Status: done (2026-12-13). This is a correctness fix (S2, wrong results), not plan-parity work. No planner change.

## The defect

`ALTER TABLE ... ADD COLUMN ... DEFAULT <const>` does not rewrite the table. The value for rows older than the column is kept beside
it, in memory as `catalog.Column.MissingValue` and on disk as `atthasmissing` and `attmissingval` in pg_attribute
(`StoreAttrMissingVal`, heap.c). goopg wrote the disk half but never read it: after a restart those rows read NULL, aggregates
skipped them, and an index scan did not find them. The next ALTER TABLE then rewrote the pg_attribute row without the value, which made
the loss permanent.

## What goopg does now

`loadUserTablesFromHeap` decodes the whole pg_attribute row when `atthasmissing` is set and fills `MissingValue` from
`attmissingval`, as `RelationBuildTupleDesc` (relcache.c) does for `TupleConstr.missing`. `executor.MissingValueFromCatalog` takes
the one element out of the array, typed by the column. The load runs for every database, after the user-defined types, and on a
standby. It also reads the values PG 18.3 wrote, for types whose default goopg itself does not store.

A value that cannot be read is logged as a warning and the rows read NULL, as before. It does not stop the startup.

## Not covered

- Which defaults get a stored value at all is unchanged. goopg knows a few literals only, so for a date, array, interval, enum,
  domain, cast or expression the old rows read NULL without any restart (M0150-0015).
- A column whose value an older binary already lost through an ALTER TABLE after a restart stays NULL.
- `attmissingval` selected as text prints garbage (M0150-0030).
- goopg stores jsonb as text and an enum as its label, so it cannot read either from rows or defaults that PG wrote (ledger,
  2026-09-05, take3-D-02).

## Verification

- `TestPort_FastDefaultsSurviveRestart`: thirteen types, an index scan, inheritance, a partition, SET DEFAULT and a type change; after a
  clean restart, after further ALTER TABLE, UPDATE and DROP COLUMN, and after a crash; in two databases.
- `TestPort_FastDefaultsOfPGPrimary`: a goopg standby of a PG 18.3 primary reads PG's values, including a compressed one.
- By hand: a cluster written by the previous build and opened by this one gives the same answers.
- Regress fast_default, alter_table and inherit: unchanged against the previous build.
