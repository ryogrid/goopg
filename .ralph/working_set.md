# Working Set — loop end 2026-12-15 (P0-E14 [x])

- Task: P0-E14 done (banner item 0, "Wrong results" list).
- Files: executor/deferred_trigger.go (new queue + firing);
  executor/operators_trigger.go (queue deferred constraint triggers);
  executor/operators_tx.go (COMMIT + SET CONSTRAINTS IMMEDIATE);
  executor/session.go (queue field, reset); postmaster/txn_verb.go (simple-query
  COMMIT); testport/deferred_constraint_trigger_test.go.
- Findings: SET ROLE half already fixed at 852c50c1e; deferred constraint
  triggers fired per row.
- Filed: M0150-0055 (AFTER ROW triggers per row, not end of statement),
  -0056 (old.col in INSERT trigger errors), -0057 (no CONTEXT on trigger
  RAISE). Next free id: M0150-0058.
- Next step: re-read the banner; next on the "Wrong results" list is P0-E27.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out
  intermittently.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: see the commit message of P0-E14.
- In-flight: none.
