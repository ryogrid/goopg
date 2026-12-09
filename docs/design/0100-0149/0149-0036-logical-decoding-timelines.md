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
