# Numeric division of a zero dividend prints PG's scale (P0-E11)

Status: done 2026-12-15.

## Problem

`0::numeric / 3` printed `0` where PG 18.3 prints `0.00000000000000000000`, and
`0::numeric / 12345.67` printed `0.00` (PG: 24 zeros). TPC-DS Q12/Q20/Q98 show
it for a zero-revenue item's ratio; the sf025 checksum normalises trailing
zeros, so the gate did not see it.

PG's `select_div_scale` (numeric.c) has no zero-dividend shortcut. A zero
dividend has weight 0 and first digit 0, so the quotient weight and the result
scale still come from the divisor. `div_var` then returns zero at that scale.
goopg short-circuited a zero numerator at max(dscale_a, dscale_b, 0) in three
places:

- `numericDivInt64Fast`;
- `numericDivBig`;
- `numericDivScaleInt64` (a "defensive" 0).

## Changes (internal/executor/numeric.go)

- All three zero arms return zero at `numericDivScale(0, divisor, da, db)`.
  `nbaseWeightAndFirstDigit` already gives PG's (0, 0) for a zero mantissa.
  The divisor-is-zero check still runs first.
- numeric division and modulo by zero report `division by zero` with no
  position. `numeric_div`/`numeric_mod` set no errposition, and goopg already
  printed none for integer and float division.
- `TestNumericDivInt64FastZeroNumerator` pinned the old max(dscale) value (4).
  It now expects 16, which is what PG 18.3 gives for `0.0000::numeric / 0.07`.

## Verification

- Repro (`analysis/p0e11/zero-dividend-scale-repro.sql`) values identical to
  `analysis/p0e11/pg18.out`. A wider probe (divisors with large and negative
  weight, a typmod'd divisor, `sum()/3`, `0/0`, `%`) is identical to PG.
- `TestPort_NumericZeroDividendScale` passes on both the PG 18.3 arm and the
  goopg arm. Every check fails on HEAD's numeric.go.
- Regress against a HEAD binary, 27 cases: window 1026→1021, the removed lines
  being exactly the zero-ratio rows; no other change (plpgsql flaps).
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep, TPC-H acceptance arm
  (values identical to arm-p0e10).
