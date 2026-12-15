# Working Set — loop end 2026-12-16 (M0149-0001h1a79a [x])

- Task: M0149-0001h1a79a (banner item 0, "Wrong results" list) — interval
  input overflow raised as PG does instead of wrapping.
- Files: parser/interval_accum.go (new: itmAccum, IntervalStatus,
  IntervalInputError), parser/interval.go (status decoders,
  parseYearMonthField64, checked IntervalUnitToParts, IntervalUnitKnown),
  parser/support.go + select.go (overflowing literal left to interval_in),
  executor/expr.go (intervalInputExecError, justify fixes), codec.go,
  codec_array.go, btree_interval_key.go, interval_cast_test.go (22015 for
  1-12/1-13/1--2), testport/interval_input_overflow_test.go, regress
  inventory (interval 570→259). Design:
  docs/design/0100-0149/m0149-0001h1a79a-interval-input-overflow.md.
- Filed: M0150-0074 (make_interval missing). Next free id: M0150-0075.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0001h1a81b.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062, -0073 (S2); owner
  action M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats, rowtypes;
  join (timeouts, row order M0150-0065). Run regress A/B HEAD and new
  sequentially (port lock). Never cd into postgres/ (moves the session).
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, parser tests, tpch-spotcheck, tpcds-sf025, acceptance
  arm (baseline tmp/arm-h1a79a.txt) — all PASS; out of fire-set scope.
- In-flight: none.
