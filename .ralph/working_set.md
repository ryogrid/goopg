# Working Set — loop end 2026-12-16 (M0149-0001h1a78e [x])

- Task: M0149-0001h1a78e (banner item 0, "Wrong results" list) — subscripts
  of a multidimensional array.
- Files: executor/array_multidim.go (new: parseMDArrayText, mdArray.element,
  arrayTextIsMultiDim), executor/expr.go (array_subscript takes n
  subscripts), optimizer/planner.go (fold the subscript chain),
  executor/operators_explain.go (deparse n subscripts),
  parser/expr.go + support.go + grammar/pg_grammar.y (BaseParenthesized via
  subscriptAfter; goldens gain the field), testport/multidim_subscript_test.go,
  regress inventory (arrays 747, domain 384). Design:
  docs/design/0100-0149/m0149-0001h1a78e-multidim-subscripts.md.
- Findings: the parenthesized `(f1[1])[1]` must not fold (domain.sql arrays
  of domain arrays); the parser loses parens, so the `)` before `[` marks it.
- Filed: M0150-0072 (2-D arrays cannot be stored), M0150-0073 (S2:
  multidim slices + array_dims/ndims/length). Next free id: M0150-0074.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0001h1a79a.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062, -0073 (S2); owner
  action M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats, rowtypes;
  join (timeouts, row order M0150-0065). Run regress A/B HEAD and new
  sequentially (port lock).
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, parser tests + goldens, tpch-spotcheck, tpcds-sf025,
  acceptance arm (baseline tmp/arm-h1a78e.txt), fire set (99/99, no change)
  — all PASS.
- In-flight: none.
