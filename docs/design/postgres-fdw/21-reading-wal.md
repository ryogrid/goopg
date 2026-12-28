# 21. Reading pg_wal at start

A shard or coordinator that starts must not need memory in proportion to `pg_wal`. goopg read all segments into one slice, decoded all records into another, and did so up to three times. With 609 MB of WAL after a kill, a start took 1.4 GB and 37 s. With 2.1 GB and a high `GOMEMLIMIT` it took 13 GB. Now 545 MB of WAL need 173 MB, of which 145 MB are the server without WAL.

## PostgreSQL

- `InitWalRecovery` takes the checkpoint record's position from `backup_label` if there is one, otherwise from pg_control. It reads that one record and stops with PANIC "could not locate a valid checkpoint record at %X/%X" if it is not valid, then checks that a record can be read at `redo`.
- Recovery is needed if `redo` is before the checkpoint record, the state is not `DB_SHUTDOWNED`, there is a signal file or a `backup_label`. Otherwise no other record is read.
- `PerformWalRecovery` reads one record after the other from `redo`, in one pass for all resource managers, and applies each before the next is read. `XLogReaderState` has a buffer for a page and one for a record.
- The end of WAL is the first record that does not pass the checks: page header with address, `xl_prev`, length, CRC. Nothing behind it is read. `FinishWalRecovery` returns that position, and new WAL is written there.

## Who reads pg_wal in goopg

| Reader | Before | Now |
|---|---|---|
| Redo in `initdb.Open` | all segments and records in memory, then the records from `redo` | one record at a time from `redo` |
| `preflightIndexAMRecords` | the same slice | gone, see below |
| `PGEndOfWALMessage`, `FindMissingContrecord` | one more full read each | the redo reader answers both at its end |
| `replayCLogFromWAL`, `restoreTwoPhaseData`, `replayNextOIDFromWAL`, `walHasXactRecords` | one shared slice of all records (`recovery_cache.go`), the OID one more | applied record by record in the redo loop |
| `walEndLSN` (move of template1, old directories) | all | the end that a reader finds |
| `RunArchiveRecovery` | per segment: that segment and all that follow it | one reader that asks for the next segment when it needs it |
| `detectWritePos` (WAL writer) | reads files from the newest down until one is valid | redo gives the writer the end and the last record; the function is left for a writer without redo |
| Standby replay, logical decoding, slots, walsender, summarizer | `RecordIterator`: one record or page at a time from their position | unchanged |
| Checkpointer, retention, archiver, base backup | names of files, or copies files | unchanged |
| `ReadAll`, `DiscoverLastCheckpointLSN`, `ReadSegmentRecords` | all | only tests use them |

goopg has no program like pg_waldump or pg_rewind of its own.

Nothing needs WAL from before `redo`. The commit log, multixacts, prepared transactions, replication origins, sequences and catalogs are in files that the checkpoint wrote. An `XLOG_NEXTOID` record before `redo` is contained in the `nextOid` of the checkpoint, since the checkpoint samples it after `redo`. `walHasXactRecords` protects an empty commit log of a directory without the feature line; such a directory with a checkpoint after its first commit has a commit log that is not empty.

## The reader

`walReader` (`xlog/wal_reader.go`) holds a window of whole pages: 256 kB, more only while a longer record is read. The rules for what a record is are those of `readAllPageAware`, which becomes a loop over the reader, so its tests stay valid. A length in a damaged header is not trusted: pages are added one by one, and each must have a valid header before the next is read.

- **Start.** `redo` is the end of the previous record, so it can be at a page boundary, before the page header, or in the unused rest of a segment. The reader begins with the page of `redo`, skips the rest of a record that began before it, and returns the first record that ends behind `redo`. No earlier page is read, so earlier segments can be missing.
- **End.** The reader gives the reason, PostgreSQL's message, and the start of an incomplete record.
- **WAL behind the end.** If a complete record stands behind an invalid one, the reader returns `ErrEarlyEndOfWAL`. It looks page by page up to the last segment whose first page has its own address, so recycled segments cost one read of the header each. The start only logs a warning and goes on, as PostgreSQL does without looking. See "The writer leaves no hole".

## The order in `initdb.Open`

1. `backup_label`. Without a signal file its checkpoint record and redo point must be in `pg_wal`, otherwise the start fails with PostgreSQL's message and hint. The checkpoint is written to pg_control, then the file is renamed to `backup_label.old`, both before redo. A crash later starts at the same place. Until now such a start ignored the label and lost the changes between the two checkpoints. At the end of redo, `WAL ends before end of online backup` is raised if the label asks for the end of the backup and its record was not seen; pg_control keeps this across starts.
   - A standby does the same if the checkpoint is in `pg_wal`. If only later WAL is to come, pg_control gets the position of the label (`AdoptLocation`). If `pg_wal` has segments but not that of the label, the start fails: goopg cannot fetch WAL in front of the segments it has.
   - The start point of the backup stays in pg_control until its end has been replayed (`CheckBackup`, `ClearBackup`). Until then a standby is not consistent: it takes no connections and cannot be promoted. Until now it was consistent at once and could show files copied at different times. The end is the record `XLOG_BACKUP_END`. A backup made on a standby has none; its label says `BACKUP FROM: standby`, and its end is the minimum recovery point in its pg_control, which `BASE_BACKUP` reads after the other files. goopg wrote `primary` before.
   - With `recovery.signal`, `RunArchiveRecoveryWith` begins at the label, as before.
2. The state of transactions is opened: commit log, replication origins, files of `pg_twophase` (`StartupCLOG`, `StartupReplicationOrigin`, `restoreTwoPhaseData`).
3. The checkpoint record of pg_control is read. If it is not valid, or if no record is at its redo point, the start fails with PostgreSQL's message; valid WAL behind the damage does not change that. This does not apply to a standby or with `recovery.signal`, where WAL can come from elsewhere, or without pg_control.
4. Redo, one pass from the one redo point (`xlog.Redo`). For each record, first the part of transactions (next xid for every record, commit log, origins, prepared transactions, next OID), then its pages. After a clean shutdown the reader tries one record behind the checkpoint record. If there is one, the start becomes a crash recovery.
5. The record for a missing continuation (`XLOG_OVERWRITE_CONTRECORD`), which PostgreSQL also writes after redo. Not as a standby or with `recovery.signal`.
6. The WAL writer begins at the end that redo has found.

Without pg_control, which PostgreSQL does not start with, a pass over the WAL finds the last checkpoint first.

**Records without redo.** goopg has no redo for hash, GIN, GiST, SP-GiST and BRIN. A pass before redo looked for them, so that a refused start changed nothing. Now redo stops at the first such record with the error. The directory is then as after a crash during recovery: the redo point has not moved and pages are not changed by records older than they are. PostgreSQL can still recover it (`TestE2E_GoopgCrashStartOnPGDataDirGINRefusal`).

`restoreTornFromNextImage` looks for a later record with a second reader. It runs only for a torn page.

If the segment of the redo point is not in `pg_wal` of a standby or with `recovery.signal`, later local segments do not move the start: the writer is put at the redo point and the WAL in between is fetched. PostgreSQL refuses this after a crash as a primary; goopg does not.

A prepared transaction whose state file is still there although the commit log has its end is dropped (`ProcessTwoPhaseBuffer`). With `recovery.signal` prepared transactions get their process slots after archive recovery, which can still finish them.

**Archive recovery** reads the segments as one stream. The timeline of a segment is chosen, and the file restored, when the reader reaches it. Before, each segment was read alone, and a record that goes on in the next segment was lost if that segment was not there yet. It begins where the first pass ended, or at the redo point if that read nothing. If the last record is a segment switch, the new timeline begins with the next segment.

## The writer leaves no hole

The refusal at an early end (M0131-S30.2) came from two defects of the writer: the record that filled the end of a segment overwrote a page header (S30.1, S30.1b). That filling does not exist any more: since M0149-0017d records go on in the next segment, as in PostgreSQL. What remains is PostgreSQL's rule: `FlushUpTo` waits for all insertions before the position, writes in order, syncs all segments up to it and only then confirms.

Three places broke the rule and are repaired:

- A record that failed after its place was reserved was replaced by zeros. Recovery ended there and lost confirmed commits of others behind it. An empty record (`XLOG_NOOP`) takes the place now, before the range is published. If the range cannot be written at all, the process ends (PANIC in PostgreSQL).
- After a failed sync the next one could succeed without the data being on disk. The process ends now, as in PostgreSQL (PANIC in `issue_xlog_fsync`); the next start sees what the disk has.
- A checkpoint between the record of a `PREPARE TRANSACTION` and its registration did not save its state, and redo began behind the record. The checkpoint waits now (`DELAY_CHKPT_START`).

## Tests

- `TestWALReaderWindow`: the same records and end for random WAL with random damage, whatever is read at once. Against the function it replaces, 6000 such WALs gave no difference.
- `TestAckedRecordsSurviveCrash`: eight writers; the files at random moments, with a part of the last write after `kill -9`, and with any of the pages that are not synced after a loss of power. Every confirmed record is found, and after `kill -9` nothing stands behind the end.
- `TestRedoRecordDamaged`, `TestStandbyConsistencyPoint`, `TestRecordNotEncodedLeavesNoHole`, `TestSyncFailurePanics`, `TestDelayCheckpointWaitsForPrepare`, `TestIndexAMRefusalStopsRedo`.
- `TestPort_WALStart`, on goopg and PostgreSQL: `backup_label` without WAL, with all, without the end of the backup; archive recovery with records across segments; a backup made on a standby; old segments missing, a gap, the redo segment only in the archive, no checkpoint record.
