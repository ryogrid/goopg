# Working Set — loop end 2026-12-15 (P0-E10 [x])

- Task: P0-E10 done (banner item 0, "Wrong results" list).
- Files: executor/expr.go (compareEq int↔string arms removed; tryParseStringAs
  KindInt uses parseIntegerInput); executor/unknown_literal.go (coercedItems
  serves KindInt); testport/int_in_literal_test.go.
- Findings: compareEq compared an integer to a literal's text; ParseInt also
  rejected ' 2001', '1_0', '0x0b'. Either half of the fix alone passes the test.
- Filed: M0150-0054 (invalid IN literals accepted). Next free id: M0150-0055.
- Next step: re-read the banner; next on the "Wrong results" list is P0-E11.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: see the commit message of P0-E10.
- In-flight: none.
