# Working Set — loop end 2026-12-15 (P0-E27 [x])

- Task: P0-E27 done (banner item 0, "Wrong results" list).
- Files: optimizer/initplancharge.go (partialWall mark + helpers);
  optimizer/planner.go (subqueryHasNoPartialPaths, parserLimitNeeded, mark in
  planSubqueryRangeVar); optimizer/parallel.go (drivingScan stops at a wall);
  testport/ordered_subquery_agg_test.go.
- Findings: two split producers (upper-rel addPartialAggSplitPath and post-pass
  findPartialSubtree) both use drivingScan; the trivial SubqueryScan strip runs
  before the post-pass, so the mark must sit on the subquery's own top node.
- Filed: M0150-0058 (parallel backward index scan errors). Next free id:
  M0150-0059.
- Next step: re-read the banner; next on the "Wrong results" list is P0-E28.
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
- Gates run: see the commit message of P0-E27.
- In-flight: none.
