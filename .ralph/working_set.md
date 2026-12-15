# Working Set — loop end 2026-12-16 (M0149-0001l [x])

- Task: M0149-0001l (banner item 0, "Wrong results" list) — casts to
  numeric(p) used p as the scale and skipped the overflow check.
- Files: optimizer/planner.go (encodeTypmod numeric(p) → (p<<16)|0),
  executor/expr.go (cast applies applyNumericTypmod),
  executor/numeric_typmod.go (infinity rejection),
  testport/numeric_precision_cast_test.go, regress inventory (numeric
  864→857). Design: docs/design/0100-0149/m0149-0001l-numeric-precision-cast.md.
- Filed: M0150-0077 (negative numeric scale syntax). Next free id: M0150-0078.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0099.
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
  tmp/arm-h1l.txt), fire set (99/99, no change) — all PASS.
- In-flight: none.
