# M0149-0036 — Port recovery/t/010\_logical\_decoding\_timelines.pl

010 checks that a logical slot survives on a standby made from a cold
filesystem backup:
- DROP DATABASE replay drops the database's slot there;
- a slot created after the backup does not appear;
- hot\_standby\_feedback gives the standby's physical slot an xmin and a
  catalog\_xmin on the primary;
- after promotion the old slot decodes every change across the timeline
  switch, through SQL and through pg\_recvlogical.

Prerequisite M0149-0035a (test\_decoding, SQL decoding, pg\_recvlogical)
landed first.

## Port

`TestPort_Recovery010LogicalDecodingTimelines`
(internal/testport/recovery\_010\_logical\_decoding\_timelines\_test.go) runs
the three pairings:
- all-goopg;
- PG 18.3 primary with a goopg standby;
- goopg primary with a PG 18.3 standby.

PG nodes use the test-module toolchain (test\_decoding). The port is gated by
`GOOPG_TAP_010` until the third pairing passes.

## Slice 1 (2026-12-10)

**DROP DATABASE replay** (dbase\_redo's XLOG\_DBASE\_DROP arm):
- `applyDbaseDrop` calls `DbaseRedoState.DropDBSlots`
  (ReplicationSlotsDropDBSlots), which a goopg standby installs over its
  slot registry;
- it removes the database directory in every tablespace the record lists
  (`decodeXLogDbaseDropTablespaces`, GetDatabasePath), not only
  base/\<db\>.

**A logical slot's catalog\_xmin.**
- Creation sets it to the oldest running xid: the SQL function and the
  walsender's CREATE\_REPLICATION\_SLOT, through
  `Config.OldestSafeDecodingXid` and the new
  `transam.Manager.OldestRunningXid` (running\_xacts' oldestRunningXid).
  This is CreateInitDecodingContext's GetOldestSafeDecodingTransactionId.
  Before this, goopg's logical slots had none, so a standby had no
  catalog\_xmin to report through hot\_standby\_feedback.
- `Slots.advanceCatalogXminLocked` (LogicalIncreaseXminForSlot) moves it to
  the oldest running xid whenever the slot's restart\_lsn catches up with
  confirmed\_flush (nothing in flight). This happens on subscriber feedback,
  SQL get and advance. Without it every logical slot would pin goopg's
  single global vacuum horizon at its creation xid.

**Result.** all-goopg and PG-primary/goopg-standby pass. goopg-primary/PG
standby fails at the post-promotion decode: PG's
`could not map filenumber "base/5/16385" to relation OID`.
RelidByRelfilenumber scans `pg_class_tblspc_relfilenode_index` (3455),
which goopg does not maintain for relations it creates. That maintenance
was withdrawn because a PG node promoted from goopg then tripped
`Assert(tuplesz <= BTMaxItemSize)` (executor/sys\_catalog\_index\_generic.go,
M0149-0001g lineage).

**Next.** Maintain 3455 for goopg-created relations without the
BTMaxItemSize assertion (find which index tuple is oversized in
TestE2E\_FailoverGoopgToPG). M0149-0129 (no running-xacts record at slot
creation) may also be needed for that pairing.

## Slice 2 (2026-12-10)

- **pg\_class\_tblspc\_relfilenode\_index (3455) is maintained again.**
  pg\_class rows go through the generic catalog-index maintenance
  (`catalogIndexDefs[1259]`: reltablespace, relfilenode). It had been held
  back over a BTMaxItemSize assertion in TestE2E\_FailoverGoopgToPG (2 of 5
  runs in November). With today's engine that test passed 15 of 15 runs with
  the index maintained. PG's RelidByRelfilenumber now finds goopg-created
  relations, and the "could not map filenumber" error is gone.
- **Logical slot creation logs XLOG\_RUNNING\_XACTS** (`executor.LogStandbySnapshot`,
  ReplicationSlotReserveWal → LogStandbySnapshot), from the SQL function and
  from the walsender (`Config.LogStandbySnapshot`). A PG node decoding the
  slot finds a consistent point right after the slot's restart point, so it
  no longer skips the first transactions. This is the substance of
  M0149-0129.
- **Remaining failure (goopg primary, PG standby).** The transaction that
  created `decoding` after the slot is now decoded, but PG's historic catalog
  snapshot does not see its pg_class row. PG marks a transaction as
  catalog-modifying from XLOG\_HEAP2\_NEW\_CID records (log\_heap\_new\_cid)
  or an XLOG\_XACT\_INVALIDATIONS record (LogLogicalInvalidations).
  goopg writes neither for its catalog changes at wal\_level = logical
  (SnapBuildXidHasCatalogChanges).

Next: emit XLOG\_XACT\_INVALIDATIONS (or NEW\_CID) for catalog-modifying
transactions under wal\_level = logical.

Checks: alter\_table regress 614 (unchanged; one run read 616 and two reruns
614, a flake); create\_table 119 (unchanged).

## Slice 3: catalog changes in the WAL; port passing (2026-12-10)

`logLogicalCatalogChange` (executor/operators\_ddl.go, called by
`writeHeapRowCanonical`) is LogLogicalInvalidations for goopg's catalog
writes. At `wal_level = logical`, the first catalog row a (sub)transaction
writes within a statement appends XLOG\_XACT\_INVALIDATIONS
(`xlog.EncodeXactInvalidationsPG`):
- the body is xl\_xact\_invals with one SharedInvalRelcacheMsg
  {id -2, dbId, relId} for the catalog written;
- the xid is in the record header.

PG's decode.c then calls ReorderBufferXidSetCatalogChanges, so the
snapshot builder counts the transaction as catalog-modifying and the
historic snapshot sees its pg\_class / pg\_attribute rows. goopg's own
decoder reads the live catalog and ignores the record; goopg's redo treats
it as a no-op.

**Result.** TestPort\_Recovery010LogicalDecodingTimelines passes on all three
pairings. It is ungated and promoted to `port` / pass-required. The
logical-decoding ports and subscription 001–004 and 006–012 still pass.

Ledgered:
- the relcache message names the catalog written, not the user relation;
  PG logs the precise catcache/relcache messages;
- only rows written through `writeHeapRowCanonical` are covered; in-place
  updates and xmax stamps are not;
- goopg writes no XLOG\_HEAP2\_NEW\_CID, so a decoder cannot tell catalog
  versions apart within one transaction (command ids).
