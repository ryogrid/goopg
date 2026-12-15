# Working Set — loop end 2026-12-15 (M0149-0127 [x])

- Task: M0149-0127 done (banner item 0, data loss list). Nothing half-finished.
- Files: replication/sql_slot_changes.go (runSQLDecoding);
  testport/sql_decoding_open_xact_test.go.
- Key symbols: runSQLDecoding, Slots.AdvanceLogicalFeedback,
  Decoder.SafeRestartLSN, Decoder.SetRecordStart.
- Findings: reproduced; SQL decoding moved restart_lsn past an open
  transaction's first record. The walsender and slot advance already capped it.
- Next step: banner item 0, M0149-0128 (a renamed database gets its old name
  back after a restart). Reproduce first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049 (S2); owner action M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them. The PG 18.3 build has no test_decoding.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0127.
- In-flight: none.
