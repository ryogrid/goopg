# Working Set — loop end 2026-12-15 (P0-E9 [x])

- Task: P0-E9 done (banner item 0, "Wrong results" list, after M0149-0001h1a75).
- Files: executor/codec.go (numeric decode returns the special Datum);
  executor/expr.go (numericSpecialDatum, compareDatum hook, evalBinary hooks,
  unary minus, abs); executor/numeric_special.go (new: numericSpecialArith,
  compareNumericSpecial); executor/operators_storage.go (seqScanOp raises
  scanDecodeError instead of skipping); testport/numeric_special_scan_test.go.
- Key symbols: numericSpecialDatum, numericSpecialArith, compareNumericSpecial,
  scanDecodeError.
- Findings: NUMERIC_SPECIAL decoded to text "NaN" that parseNumeric rejected;
  the scan skipped the tuple. Exposing the rows needed arithmetic and ordering
  for the specials (the window regress case regressed until they were added).
- Filed: M0150-0052 (numeric functions / window RANGE on specials), M0150-0053
  (FK checks and apply worker still skip undecodable tuples; possible S2).
  Next free id: M0150-0054.
- Next step: re-read the banner; next on the "Wrong results" list is P0-E10.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: see the commit message of P0-E9.
- In-flight: none.
