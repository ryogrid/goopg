# Working Set — loop end 2026-12-16 (M0149-0001h1a84 [x])

- Task: M0149-0001h1a84 (banner item 0, "Wrong results" list) — RETURNING
  ctid reported NULL.
- Files: executor/operators_storage.go (returningSlot, retTID on
  insert/update/deleteOp, tryApplyHOTUpdateOut), executor/operators_upsert.go
  (retTID), testport/returning_ctid_test.go. Design:
  docs/design/0100-0149/m0149-0001h1a84-returning-ctid.md.
- Findings: RETURNING xmin is M0146-0239 (out of scope). brin regress now
  finishes (was TIMEOUT).
- Filed: M0150-0076 (MERGE RETURNING ctid). Next free id: M0150-0077.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0001l.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062, -0073 (S2); owner
  action M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats, rowtypes;
  join (timeouts, row order M0150-0065). Never cd into postgres/.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, tpch-spotcheck, tpcds-sf025, acceptance arm (baseline
  tmp/arm-h1a84.txt) — all PASS; out of fire-set scope.
- In-flight: none.
