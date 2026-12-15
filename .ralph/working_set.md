# Working Set — loop end 2026-12-15 (P0-E12 [x])

- Task: P0-E12 done (banner item 0, "Wrong results" list).
- Files: executor/operators.go (projectOp.copyComputed, ownComputedValue);
  executor/scan_borrow.go (markScanBorrowChain marks Projects);
  executor/operators_join_agg.go (aggregateOp.retainOwned + retain at every
  retention site); executor/executor.go (sets retainOwned with the borrow);
  testport/computed_key_arena_alias_test.go.
- Findings: computed values over arena cells carry ArenaID 0 but alias the
  arena; the same bug made a merge join on substr return 147M rows (HEAD).
- Lesson: scratch .go copies under tmp/ break the units gate (build failed).
- Next free id: M0150-0055.
- Next step: re-read the banner; next on the "Wrong results" list is P0-E13.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: see the commit message of P0-E12.
- In-flight: none.
