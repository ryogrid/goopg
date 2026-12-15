# Working Set — loop end 2026-12-15 (M0149-0124 [x])

- Task: M0149-0124 done (banner item 0, data loss list). Nothing half-finished.
- Files: executor/unique_insert.go (new: stripes, probes, waitForKeyHolders);
  executor/{operators_storage (checkUniqueIndex, scanUniqueKey,
  tupleHoldsUniqueKey, UPDATE FROM check), operators_upsert, deferred_unique,
  deferred_exclusion, applyworker*, context, session}.go;
  optimizer/{plan,planner}.go (OnConflictPlan.AllArbiters).
- Key symbols: insertUnique, uniqueStripeOf, keepUniqueProbe,
  takeUniqueProbe, insertArbiterEntry, applyLateConflict.
- Findings: any two sessions could store one key twice (check before heap
  write, index insert after it). Fixed with per-key stripe locks and a
  counter. Also six one-session duplicate paths, a DO NOTHING hang (withdrawn
  speculative rows waited for), and all-sessions-fail on one key.
- Rule: compare a server build's behaviour to PG with the same script before
  calling a result right; several "fixes" here first moved the failure.
- Filed: M0150-0048 (batch undo after ReadyForQuery, flaky postmaster tests),
  M0150-0049 (possible S2: UPDATE ... FROM updates no row under concurrent
  failing updates).
- Next step: banner item 0, M0149-0127 (SQL decoding loses an open
  transaction's changes). Reproduce first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049 (S2); owner action M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them; slow psql-script reproductions must be
  small. `setsid` returns at once while its job keeps running.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0124.
- In-flight: none.
