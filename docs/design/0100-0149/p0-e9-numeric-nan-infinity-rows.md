# Rows with numeric NaN or ±Infinity are returned (P0-E9)

Status: done 2026-12-15.

## Problem

A `numeric` column holding `NaN`, `Infinity` or `-Infinity` was stored correctly,
as a NUMERIC_SPECIAL header, but the row then vanished from every scan.
`count(*)` still counted it, because it decodes nothing. In the repro
(`analysis/p0e9/numeric-special-repro.sql`):

- `SELECT t, n FROM zn` returned 3 of 6 rows;
- an equi-join on the column returned 3 of PG's 5 rows.

The chain of causes:

1. The heap decode (`internal/executor/codec.go`, numeric arm) handed a payload
   with no int64 mantissa to `NumericTextFromStoredPayload`. That correctly
   gives `NaN` / `Infinity` / `-Infinity`, but the result then went to
   `parseNumeric`, which cannot read those spellings, so the decode failed.
2. `seqScanOp.Next` skipped any tuple it could not decode (`continue`), at six
   places. PG reads every visible tuple or raises.

With the rows visible, three more gaps showed up. Each one turned rows that used
to vanish into errors or wrong answers (the window regress case got worse until
they were fixed):

- Arithmetic (`+ - * / %`) on a special failed: `operator + requires integer
  operands`.
- Comparing a special with a finite number fell back to comparing the text, so
  `-3 < '-Infinity'::numeric` was true.
- Unary minus failed on a special, and `abs('-Infinity')` stayed `-Infinity`.

## How goopg represents the specials

`'NaN'::numeric` (and the other spellings `numeric_in` accepts) evaluates to a
string Datum spelled as `numeric_out` prints it. Aggregates, output and
comparisons between two specials already relied on that. The fix keeps this
representation and makes every path produce or accept it.

## Changes

- `numericSpecialDatum` (expr.go) is now the one place that recognises the
  spellings. Both the numeric cast and the heap decode use it, so a stored
  special reads back as the value that was written.
- `seqScanOp.Next` raises `XX001 could not decode tuple: …` (`scanDecodeError`)
  instead of skipping the tuple.
- `internal/executor/numeric_special.go`:
  - `numericSpecialArith` ports the NUMERIC_IS_SPECIAL branches of
    `numeric_add`, `numeric_sub`, `numeric_mul`, `numeric_div` and `numeric_mod`
    (numeric.c):
    - NaN propagates;
    - Inf − Inf, Inf × 0 and Inf / Inf give NaN;
    - Inf / 0 and Inf % 0 raise `division by zero`, with no position;
    - finite / Inf is 0, and finite % Inf is the dividend.
  - `compareNumericSpecial` gives `cmp_numerics`' order:
    -Infinity < every finite value < Infinity < NaN, and NaN = NaN.
    `compareDatum` calls it before its text fallback.
- `evalUnary` negates a special; `abs(-Infinity)` is Infinity.

## Verification

- Repro output now identical to `analysis/p0e9/pg18.out`.
- `TestPort_NumericSpecialValuesScan` (PG 18.3 arm and goopg arm, before and
  after a restart) covers:
  - seq scan, sort, GROUP BY, min/max/count, hash join, a range qual, and an
    index scan on a numeric primary key.
  - With the decode fix switched off, the goopg arm fails, now with the
    XX001 error rather than missing rows.
- A probe of every operator over {NaN, ±Infinity, 0, 2.5, −3} is identical to
  PG.
- Regress cases, against a binary built from the previous commit (39 cases;
  mismatched lines):
  - numeric 871→864, window 1058→1026; no other case changed;
  - plpgsql moved within its known flapping range;
  - `join` times out on both binaries.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep, TPC-H acceptance arm
  (24 MATCH, values identical to arm-h1a75).

## Left open

- Other readers still skip a tuple they cannot decode:
  - the FK checks (`operators_fk.go`, two sites);
  - the apply worker's lookup (`applyworker_lookup.go`).

  Filed as M0150-0053.
- Some numeric functions and window frames are now reached by special values
  and give wrong answers: `gcd`/`lcm` of Infinity, and window RANGE frames with
  infinite offsets. Filed as M0150-0052; these rows used to be missing
  altogether.
