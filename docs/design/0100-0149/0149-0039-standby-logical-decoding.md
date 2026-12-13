# M0149-0039: port recovery/t/035_standby_logical_decoding.pl

Upstream: `postgres/src/test/recovery/t/035_standby_logical_decoding.pl`. The test covers logical decoding on a hot
standby, the recovery conflicts that invalidate a standby's logical slots, and promotion. The Go port is
`TestPort_Recovery035StandbyLogicalDecoding` (`internal/testport/recovery_035_standby_logical_decoding_test.go`),
ungated and promoted to `port` on 2026-12-12, once every section passed.

It runs in four pairings:
- all-goopg;
- a PG 18.3 primary with a goopg standby;
- a goopg primary with a PG 18.3 standby;
- all-PG 18.3, as the port's own reference.

PG nodes use the test-module toolchain (`tmp/pg183-inj`: test_decoding, injection_points).

## Slice 1 (2026-12-11): setup, hot_standby = off, decoding on the standby

- **pg_available_extensions.** Cluster.pm's `check_extension('injection_points')` reads
  `pg_available_extensions`, which was an empty virtual view.
  - It now lists the extensions goopg ships: the executor's `knownExtensions` (the CREATE EXTENSION registry) plus
    plpgsql, with the control files' comments, through `catalog.AvailableExtensionsFunc`.
  - `installed_version` comes from the connection's database (`VirtualRowsForDB`).
- **pg_log_standby_snapshot().** `create_logical_slot_on_standby` unblocks the standby's slot creation with this
  function on the primary.
  - It is `xlogfuncs.c`'s function: it writes `XLOG_RUNNING_XACTS` (the existing `LogStandbySnapshot`) and returns
    the record's end LSN as `pg_lsn`.
  - It raises 55000 "recovery is in progress" on a standby and the wal_level message under `minimal`.
- **Startup slot check.** `Slots.CheckStartupRequirements` holds `RestoreSlotFromDisk`'s FATAL for a logical slot
  on a standby with `hot_standby = off`. `goopg start` runs it before bringing up the standby.
- **Test harness.**
  - `cluster.Start` forgets a server that exited during startup, so a test that expects a startup FATAL can fix the
    configuration and start again, as with pg_ctl.
  - New tapnode helpers: `TryStart`, `LogStandbySnapshot`, `CreateLogicalSlotOnStandby`.
- **Already worked, with no change:** a goopg standby creates logical slots (pg_recvlogical `--create-slot`) and
  decodes the primary's changes through SQL and pg_recvlogical, for both a goopg and a PG primary.

## Slice 2 (2026-12-11): another database, and subscribing to the standby

- **Another database.** Decoding a standby slot from another database fails with PG's message. No change was
  needed.
- **Publications on a goopg standby.** A subscriber subscribes to the standby with a publication created on the
  primary.
  - Before: the goopg standby's walsender logged "skipped loading publication" and sent nothing. Its `PubSub`
    registry is loaded from `pg_publication` at startup only.
  - `RefreshCatalogAfterReplay` (the standby's relcache invalidation after a replayed catalog commit) now also
    reloads publications from the replayed heaps. It prunes the ones the primary dropped:
    `reloadUserPublicationsFromHeapMode`, with prune on.
  - This works for both goopg and PG primaries: the standby reads the `pg_publication` rows either one wrote.
- **Subscriber node.** It has the standby's flavor in each pairing.

## Slice 3 (2026-12-11): scenario 1 on a goopg standby: invalidating logical slots on a catalog conflict

- **Snapshot functions.** `pg_current_snapshot()`, `pg_snapshot_xmin/xmax()` and `pg_visible_in_snapshot()` are the
  existing `txid_*` implementations under their PG 13+ names. The result types are `pg_snapshot` and `xid8`.
- **isCatalogRel.**
  - `xlog.SnapshotConflictOf` returns the record's isCatalogRel: `XLHP_IS_CATALOG_REL` on the prune records and
    `VISIBILITYMAP_XLOG_CATALOG_REL` on `XLOG_HEAP2_VISIBLE`.
  - It also covers `XLOG_BTREE_DELETE`, whose redo resolves a snapshot conflict too.
  - The replayer hook passes the flag to `postmaster.ResolveRecoveryConflictWithSnapshot`.
- **RS_INVAL_HORIZON.** At `wal_level = logical`, a catalog conflict runs `invalidateHorizonSlots`. This is
  `InvalidateObsoleteReplicationSlots(RS_INVAL_HORIZON)` as the startup process runs it.
  - `Slots.HorizonConflicts` lists the valid logical slots of the record's database whose xmin or catalog_xmin the
    horizon passes. Database 0 is a shared catalog and matches every database.
  - For an active slot, it logs "terminating process N to release replication slot …" and signals the slot's
    walsender with `PROCSIG_RECOVERY_CONFLICT_LOGICALSLOT`. The session ends with "terminating connection due to
    conflict with recovery" and counts `confl_active_logicalslot`.
  - Once the slot is free, `Slots.InvalidateHorizon` marks it `rows_removed`, saved as `RS_INVAL_HORIZON` = 2 in the
    state file, and logs "invalidating obsolete replication slot …" with PG's DETAIL "The slot conflicted with xid
    horizon N."
- **Using an invalidated slot.**
  - `ALTER_REPLICATION_SLOT` refuses an invalidated slot with the error and DETAIL of
    `ReplicationSlotAcquire(error_if_invalid)`.
  - `pg_copy_logical_replication_slot` / `pg_copy_physical_replication_slot` are implemented: `Slots.Copy` applies
    `copy_replication_slot`'s checks and messages, then clones the source's positions and xmins.
- **Movement.** Scenario 1 passes on PG 18.3 primary → goopg standby, and on the all-PG reference.
- **Goopg primaries (M0149-0039a).** Both goopg-primary pairings stop at scenario 1. PG's `VACUUM FULL pg_class`
  writes `PRUNE_ON_ACCESS … isCatalogRel: T` while it scans the catalog heaps. A goopg primary writes no prune record
  for its catalog heaps, so no standby, goopg or PG, sees a conflict.

## M0149-0039a (2026-12-11): catalog conflict records on a goopg primary

- **The catalog flag.** At `wal_level = logical`, goopg's prune records (on-access, vacuum cleanup, freeze) and
  visible records on a catalog relation now carry `XLHP_IS_CATALOG_REL` / `VISIBILITYMAP_XLOG_CATALOG_REL`. This is
  `RelationIsAccessibleInLogicalDecoding`.
  - A catalog relation is one with a relfilenode below `FirstNormalObjectId`: goopg never rewrites a catalog, so its
    relfilenode is its OID.
  - `goopg start` sets the wal_level switch with `xlog.SetWALLevelLogical`.
- **VACUUM of pg_class.** pg_class is a virtual table in goopg's catalog, but DROP TABLE marks its row dead in the
  on-disk heap `base/<db>/1259`, and VACUUM skipped every virtual table.
  - VACUUM (FULL included, which goopg runs as a lazy vacuum for catalogs) now vacuums the heap of a virtual system
    catalog that has one, in the connection's own database.
  - The shared virtual table would otherwise resolve to the default database.
  - The dead row is pruned with "PRUNE_ON_ACCESS snapshotConflictHorizon: N, isCatalogRel: T", the record PG writes
    while VACUUM FULL scans pg_class.
- **Movement.** Scenario 1 passes in all four pairings.

## Slice 4 (2026-12-11): WAL retention, scenarios 2 to 4

- **Ported.**
  - Invalidated slots do not retain WAL.
  - Scenario 2: VACUUM pg_class with hot_standby_feedback off.
  - Scenario 3: VACUUM pg_authid, a shared catalog.
  - Scenario 4: VACUUM of a user table, where no conflict is expected.
- **pg_stat_reset().** `pgstat_reset_counters` resets the current database's whole entry. goopg's reset now also
  clears its `pg_stat_database_conflicts` counters. Without that, `confl_active_logicalslot` read 2 in scenario 2.
- **Shared catalogs.** VACUUM of a shared virtual catalog vacuums its `global/<oid>` heap. The vacuum target carries
  that RelFileNode, because `Catalog.RelFileNode` cannot name database 0.
  - The prune record's database is 0, so the standby invalidates the matching slots in every database, as PG does for
    `InvalidOid`.
- **Movement.** Through scenario 4, 4/4 pairings.

## Slice 5 (2026-12-11): scenario 5, on-access pruning of a user_catalog_table

- **The gap.** goopg already prunes 035's HOT chain on access with a conflict horizon, but it marked the record
  `isCatalogRel: F`.
- **The fix.** PG treats a user table with `user_catalog_table = true` as a catalog
  (`RelationIsUsedAsCatalogTable`).
  - At `wal_level = logical`, `xlog.catalogRelForLogical` now also consults a hook. `goopg start` installs it as
    `catalog.InMemory.IsUserCatalogTableRelfilenode`.
  - The lookup matches the heap's relfilenode, so a rewritten table (`RelFileNodeOID`) is found by its new file.
  - It takes the catalog lock with `TryRLock`, because the emitters can run on a goroutine that already holds it. When
    the lock is busy it answers false (ledger).
- **Movement.** Through scenario 5, 4/4 pairings.

## Slice 6 (2026-12-11): scenario 6, the primary drops to wal_level replica

- **RS_INVAL_WAL_LEVEL.** `xlog_redo` handles `XLOG_PARAMETER_CHANGE` before updating the control file: on a hot
  standby running at `wal_level = logical`, a primary below logical invalidates every logical slot.
  - goopg: `StreamReplayer.SetParameterChangeHook` hands the replayed wal_level to
    `postmaster.InvalidateSlotsForWalLevel`.
  - That shares `invalidateObsoleteSlots` with RS_INVAL_HORIZON: terminate the active walsender, then mark the slot.
  - The cause is `wal_level_insufficient` (state-file value 4), with PG's DETAIL "Logical decoding on standby requires
    "wal_level" >= "logical" on the primary server."
- **GetActiveWalLevelOnStandby.** `replication.Config.StandbyWalLevelInsufficient` reads pg_control's replayed
  wal_level on a standby.
  - `START_REPLICATION … LOGICAL`, `CREATE_REPLICATION_SLOT … LOGICAL` and the SQL decoding functions refuse with
    "logical decoding on standby requires "wal_level" >= "logical" on the primary" before acquiring the slot, as
    `CheckLogicalDecodingRequirements` does.
  - `pg_replication_slot_advance` checks only `CheckSlotRequirements` in PG, and does not refuse.
- **Movement.** Through scenario 6, 4/4 pairings.

## Final sections (2026-12-12): DROP DATABASE, promotion, cascading standby

- **No goopg change was needed.**
  - DROP DATABASE on the primary drops the standby's slots in that database. The active pg_recvlogical ends with
    "conflict with recovery", and a slot in another database survives.
  - The standby, promoted with a cascading standby behind it, decodes the inserts from before and after the
    promotion, through SQL and through a pg_recvlogical started before it. So does the cascading standby.
- **An upstream quirk is kept.** `check_slots_dropped('drop_db', …)` passes the prefix without its underscore, so its
  two slot checks look up names that never existed. The pg_recvlogical check is the real assertion.
- **Movement.** `TestPort_Recovery035StandbyLogicalDecoding` passes every section in all four pairings. It is ungated,
  and its inventory row is `port`.

## Not yet (ledger)

- **VACUUM FULL of a catalog.** It is a lazy vacuum; PG rewrites the relation.

- **Other conflict records.** Hash, GiST and SP-GiST delete records, and `XLOG_BTREE_REUSE_PAGE`, do not yet resolve
  snapshot conflicts or invalidate slots.
- **Temporary copies.** A temporary slot copy is refused, as temporary slots are.

- **Publications outside the default database.** The publication refresh, like the startup reload, reads only the
  default database's `pg_publication`.

- **Physical slot under wal_level minimal.** RestoreSlotFromDisk's FATAL for this is deferred. goopg's walsender keeps
  pg_basebackup's `TEMPORARY` slot as a persistent slot (M0149-0138), so the check refused 024's restart to
  `wal_level = minimal` after a base backup.
- **Logical slot under wal_level < logical.** RestoreSlotFromDisk's FATAL for this is deferred. goopg does not
  refuse to create such a slot (`CheckLogicalDecodingRequirements`), so the FATAL alone would strand clusters goopg
  itself produced.
- **pg_available_extensions coverage.** It lists only the shipped extensions, not every control file.
- **plpgsql in new databases.** A database made by CREATE DATABASE has no plpgsql in `pg_extension` (M0149-0137).
