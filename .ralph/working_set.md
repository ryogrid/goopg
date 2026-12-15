# Working Set — loop end 2026-12-16 (M0149-0001h1a43 [x])

- Task: M0149-0001h1a43 (banner item 0, "Wrong results" list) — timestamp ±
  a cast to interval was rejected; the `.000000` symptom was already fixed.
- Files: parser/analyzer/analyzer.go (CastExpr arm types interval;
  42883 for an interval operand with no operator; operandTypeDisplayName),
  testport/interval_cast_arith_test.go. Design:
  docs/design/0100-0149/m0149-0001h1a43-interval-cast-operand.md.
- Key symbols: analyzeExpr CastExpr arm, operandTypeDisplayName.
- Findings: the analyzer types every cast but date/interval as unknown
  (ledger: general cast typing).
- Filed: M0150-0070 (EXPLAIN prints an interval literal as ''::interval).
  Next free id: M0150-0071.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0001h1a46.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join (timeouts,
  Hash Right Join row order M0150-0065). Run regress A/B HEAD and new
  sequentially (port lock).
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, tpch-spotcheck, tpcds-sf025 — PASS (out of fire-set
  scope; no optimizer change, so no acceptance arm); regress A/B 16 cases
  unchanged.
- In-flight: none.
