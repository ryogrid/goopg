# M0149-0039: port recovery/t/035_standby_logical_decoding.pl

Upstream: `postgres/src/test/recovery/t/035_standby_logical_decoding.pl`. The test covers logical decoding on a hot
standby, the recovery conflicts that invalidate a standby's logical slots, and promotion. The Go port is
`TestPort_Recovery035StandbyLogicalDecoding` (`internal/testport/recovery_035_standby_logical_decoding_test.go`),
gated by `GOOPG_TAP_035=1` until every section passes.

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

## Not yet (ledger)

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
