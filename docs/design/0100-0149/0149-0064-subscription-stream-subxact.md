# M0149\-0064 — Port subscription/t/016\_stream\_subxact.pl: subtransactions in logical decoding

Status: done 2026\-11\-29. Test: `TestPort_Subscription016StreamSubxact` \(three pairings\).

## What 016 found

016 streams one transaction that inserts, updates and deletes rows across four nested `SAVEPOINT`s and commits
\(publisher `debug_logical_replication_streaming = immediate`\). With a PG 18.3 publisher the goopg subscriber
already passed. With a goopg publisher the subscriber got 4 rows instead of 12, and a PG 18.3 subscriber's
parallel apply workers reported `deadlock detected`.

The cause was in the goopg logical decoder \(`internal/access/transam/xlog`\). Every change carries its
subtransaction's xid, and the reorder buffer queued it under that xid:

- without streaming, the top\-level commit sent only the top\-level changes. A goopg subscriber of
  `BEGIN; INSERT 1; SAVEPOINT s; INSERT 2; COMMIT` received only row 1, and the subxacts stayed in the buffer;
- with streaming, each subxid was streamed as a transaction of its own and never committed. That is why the
  PG subscriber started one parallel worker per subxid, and the workers deadlocked on each other's rows.

## PG's model \(reorderbuffer.c, decode.c\)

- Under `wal_level = logical`, the first WAL record of each subtransaction carries `XLR_BLOCK_ID_TOPLEVEL_XID`.
  Decoding calls `ReorderBufferAssignChild`, which makes the subtransaction a child of its top\-level
  transaction.
- A streamed transaction streams its children's changes too, in WAL order. Each change message carries the
  child's xid \(`pgoutput_change`: `xid = change->txn->xid`\).
- `DecodeCommit` folds the subxacts listed in the commit record into the transaction
  \(`ReorderBufferCommitChild`\).
- `ROLLBACK TO SAVEPOINT` writes an abort record with `xl_xid` = the subxid and its children in the record. It drops
  their changes; if the transaction was already streamed, it sends `stream_abort(toptxn, subxid)`.

## goopg implementation \(`xlog/subxact.go`\)

- `Change.SubXID` tags a change made by a subtransaction. `Decoder.ApplyChange` queues it under
  `topLevel(xid)`:
  - an assignment from a record's `TOPLEVEL_XID` block \(`AssignChild`, wired in `classifyDecodedXLog`\), else
  - the resolver `SetTopLevelResolver`. The walsender passes `transam.Manager.TopLevelXid` through
    `replication.Config.TopLevelXid`, because goopg's WAL does not write the block \(ledgered\).
- `ApplyCommitSubxactsAt` merges subxacts that are still queued on their own, in LSN order. The classifier passes
  the parsed `xl_xact_subxacts` list for COMMIT and COMMIT PREPARED.
- `ApplyAbortSubxactsAt` handles a subxid abort record:
  - it drops the changes of that subxact and its listed children from the top\-level transaction;
  - if the transaction was already streamed, it calls `StreamAbort(top, sub)`.

  A top\-level abort also drops children that are still queued on their own.
- `foldChanges` folds a DELETE \+ INSERT pair into an UPDATE only when both halves come from the same
  subtransaction, and the UPDATE keeps that subxid.
- pgoutput: `PgOutput.Change` sets `changeXid`, so `writeChange` writes the subxid on a streamed change and its
  Relation message.

## Found nearby \(filed, not worked\)

- **M0149\-0103 \(S2\)**: `ROLLBACK TO s1` keeps the rows of a child `s2` that was RELEASEd inside s1 \(goopg
  `{1,3,4}`, PG `{1,4}`\). A streaming subscriber shows PG's answer, so publisher and subscriber diverge.

## Open \(ledger 2026\-11\-29\)

- goopg does not emit `XLR_BLOCK_ID_TOPLEVEL_XID`.
  - A decoder that runs after the subxact map was pruned \(or after a restart\) falls back to the commit\-time
    merge, and streams such a subxact as a transaction of its own.
  - A transactional logical message inside a subtransaction still streams with the top\-level xid.
- A goopg parallel apply worker cannot roll back a single subtransaction \(0063c ledger row\); 018 needs it.
