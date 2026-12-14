# Working Set — loop end 2026-12-15 (M0149-0111 [x])

- Task: M0149-0111 done (banner item 0, data loss list). Nothing half-finished.
- Files: access/transam/xlog/iterator.go; replication/{walsender,
  logicalwalsender,sql_slot_changes}.go; executor/{operators_sequence,
  expr_replslot,operators_tx}.go; postmaster/twophase.go;
  testutil/tapnode/node.go (Crash).
- Key symbols: RecordIterator.SetFlushedReads, endOfWALForDecoding,
  assignXIDForSequenceWAL, Node.Crash.
- Findings: reproduced: a standby applied commits the primary lost in a crash
  and diverged. The flush limit also showed that nextval / setval never flushed
  their WAL: after a crash a sequence repeated values.
- Rule for tests: only flushed WAL is sent or decoded, so a test that appends
  WAL itself must call FlushUpTo. Node.Crash is SIGKILL; StopImmediate on goopg
  still writes the WAL buffers out.
- Next step: banner item 0, M0149-0115 (a publication created outside the
  default database is gone after a restart). M0146-0160 made publications
  per-database, so first check whether it still reproduces.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044 (S2); owner action M0146-0162c. Most urgent: -0033, -0044,
  -0042, -0040, -0037, -0015.
- Nightly: both AI-20261214 items have open tasks; a new batch may have run.
- Host: the dyigo session keeps the load at 40 to 50 at times; race-gate then
  exceeds internal/executor's 15 min limit.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0111.
- In-flight: none.
