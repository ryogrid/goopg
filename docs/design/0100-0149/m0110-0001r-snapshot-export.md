# pg_export_snapshot / SET TRANSACTION SNAPSHOT (M0110-0001r)

Status: done 2027-01-02. Origin: 002_pg_dump's `pg_dump --jobs 2` runs died on
"function pg_export_snapshot does not exist"; pg_dump's parallel workers import
the leader's snapshot.

## PostgreSQL (snapmgr.c)

- `pg_export_snapshot()` = ExportSnapshot(GetActiveSnapshot()): refused in a
  subtransaction (25001); the snapshot is copied, the exporter's top XID and
  committed children are added to xip / subxip, and a file
  `pg_snapshots/%08X-%08X-%d` (procNumber, lxid, export count) is written. The
  files go away at the end of the exporting transaction (AtEOXact_Snapshot).
- `SET TRANSACTION SNAPSHOT 'id'` (gram.y set_rest_more) = ImportSnapshot:
  before any query and not in a subtransaction (25001); REPEATABLE READ or
  SERIALIZABLE (0A000); identifier chars `0-9A-F-` (22023); file missing →
  "snapshot … does not exist" (42704); a SERIALIZABLE importer needs a
  SERIALIZABLE source and, if read-write, a read-write one; same database only
  (0A000); then SetTransactionSnapshot installs it and the imported xmin.

## goopg

- `internal/access/transam/snapshot_export.go`: `Manager.ExportSnapshot` /
  `ImportSnapshot` with an in-memory registry (`snapshotExports`) keyed by the
  PG-format name, dropped for a slot when its transaction ends
  (`manager.go` end-of-transaction path). Import sets the slot's `firstSnap`,
  `pinnedSnap` and xmin, and the SSI snapshot sequence number for SERIALIZABLE.
- `internal/executor/xact_modes.go`: `importSnapshot` (the 25001 / 0A000
  checks from `modes.snapshotSet` and `SavepointDepth`) and `exportSnapshot`
  (RR/SERIALIZABLE: the transaction snapshot; READ COMMITTED: the statement's).
- Grammar: `SET [LOCAL] TRANSACTION SNAPSHOT Sconst` in goopg_ext.y.

## Left (deferral ledger 2027-01-02)

No `pg_snapshots/` files (the registry is per server process); no source
liveness re-check at install (ProcArrayInstallImportedXmin), the lookup and
the install are separate; subxip overflow is not modelled.
