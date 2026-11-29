# M0149\-0066 — Port subscription/t/018\_stream\_subxact\_abort.pl: subtransaction aborts, apply and storage

Status: done 2026\-11\-29. Test: `TestPort_Subscription018StreamSubxactAbort` \(three pairings\).

018 streams transactions \(publisher `debug_logical_replication_streaming = immediate`\) that roll back to savepoints:
nested `ROLLBACK TO`, a RELEASEd child rolled back with its parent, and a full `ROLLBACK`. It runs them with
`streaming = on`, then `parallel`, then subscriber\-side immediate serialization. It found three defects.

## 1. A parallel apply worker could not roll back a subtransaction

A subxact stream abort failed the worker \("rolling back subtransaction … is not supported"), and the apply
worker restarted in a loop. This happened with every publisher.

PG \(applyparallelworker.c\): the worker defines a savepoint at each new subxid's first change
\(`pa_start_subtrans`\) and `RollbackToSavepoint`s on that subxid's stream abort \(`pa_stream_abort`\). The
transaction stays open.

goopg \(`applyworker_parallel.go`\):

- The leader forwards a subxact abort as one more in\-order message \(`paSend`\). If the queue was serialized, the
  message goes into `pending`, so the abort replays at commit in sequence.
- The worker logs every change it applies \(`paWorker.apply`\). `rollbackSubxact` cuts the log at the subxact's
  first change, rolls back the open transaction and re\-applies the kept part. The end state is the same as PG's
  rollback\-to\-savepoint; the mechanism is not \(ledgered\).
- The spooled path \(`streaming = on`\) already truncated the spool at the same point.

## 2. A top\-level ROLLBACK left its subtransactions "committed"

On a goopg publisher, re\-inserting a key first inserted inside a savepoint of a rolled\-back transaction failed with
`duplicate key`. And `SELECT … WHERE a >= 60` \(a bitmap heap scan\) **returned** such rows, while a seq scan did
not. These were wrong results.

PG: `RecordTransactionAbort` → `TransactionIdAbortTree` stamps the subxids aborted in clog together with the
top\-level xid.

goopg stamped only the top\-level xid, in both clog and `Manager.abortedXIDs`. The seq scan resolves a subxid
through the subxact map \(`TupleVisibleSubxactPtr`\), so it was right. The index / bitmap heap fetch
\(`followHOTChain`, which calls `TupleVisible`\) and the unique check \(`isLiveForUniqueCheck`\) asked about the
subxid itself and found it "committed".

Both stores are now stamped for the whole tree:

- the xact\-marker hook \(`initdb/open.go`\) sets every `SubxidsOf(xid, false)` aborted in clog, so the stamp
  survives a restart;
- `Manager.finish` inserts them into `abortedXIDs`.

## 3. Another transaction's rolled\-back savepoint rows blocked the unique check

`isLiveForUniqueCheck` treated a subxid that was individually rolled back \(`ROLLBACK TO`\) as dead only for the
inserting transaction itself. Once that transaction committed, the row blocked its key for everyone else. The arm
now applies to any transaction's aborted subxact, as `_bt_check_unique`'s dirty snapshot does.

Tests: TestApplyWorkerStreamedSubtransactionAbort \(spooled \+ parallel\), TestRollbackAbortsSubtransactions.

## Open \(ledger 2026\-11\-29\)

- The parallel worker re\-applies instead of using savepoints.
- The index / bitmap fetch still calls `TupleVisible` without the subxact resolver.
- A committed transaction's subxids are not stamped committed in clog \(`TransactionIdCommitTree`\).
- M0149\-0103 \(a RELEASEd child kept by `ROLLBACK TO` its parent\) is still filed; 018 passes regardless.
