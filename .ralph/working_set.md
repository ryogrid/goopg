# Working Set — loop end 2026-12-16 (P0-E30 [x])

- Task: P0-E30 done (banner item 0, "Wrong results" list).
- Files: optimizer/planner.go (planFromItem source indexes for grouped
  tables; bindingColumnOffset adds b.offset; resolveWholeRowAt uses it);
  testport/grouped_join_offsets_test.go.
- Findings: the filed values were fixed by P0-E29; t3 shared t2's source
  index; mapped positions ignored the group's offset.
- Lesson: gate stamps hash test files too — a test-only edit after the gates
  needs the gates rerun.
- Next free id: M0150-0064.
- Next step: re-read the banner; next on the "Wrong results" list is "A CREATE
  TABLE inside a rolled-back savepoint survives".
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out
  intermittently (use --case-timeout 600).
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: see the commit message of P0-E30.
- In-flight: none.
