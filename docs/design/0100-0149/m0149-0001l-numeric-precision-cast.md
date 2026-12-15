# Casts to numeric(p) and numeric(p,s) apply the typmod (M0149-0001l)

Status: done 2026-12-16.

## Problem

- `select 1.5::numeric(3), 12345::numeric(3), 1::numeric(3)` returned
  `1.500 | 12345.000 | 1.000`. PG 18.3 gives `2`, then 22003 "numeric field
  overflow" (DETAIL "A field with precision 3, scale 0 must round to an
  absolute value less than 10^3."), and `1`.
- `123.45::numeric(4,2)` was accepted; PG raises the same overflow.
- `'Infinity'::numeric(3)` was accepted; PG raises "cannot hold an infinite
  value".

## Cause

- The planner's `encodeTypmod` packed `numeric(p)` as a bare `p`. Every reader
  (the executor cast, `castTypmodArgs`) decodes `(p<<16)|s`, so `p` read back
  as the scale.
- The executor's cast arm only rounded to the scale. The precision check
  existed (`applyNumericTypmod`, the numeric() / apply_typmod port that the
  INSERT path uses) but the cast did not call it.

## Change

- `encodeTypmod`: `numeric(p)` packs `(p<<16)|0`, as numerictypmodin does.
- The executor cast arm applies `applyNumericTypmod(prec, scale)`: rounding,
  the 22003 overflow and its DETAIL. A typmod without a precision keeps the
  old round-only step.
- `applyNumericTypmod` rejects ±Infinity with apply_typmod's "cannot hold an
  infinite value"; NaN still passes. Column inserts get the same check.

## Verification

- `TestPort_NumericPrecisionOnlyCast` (PG 18.3 arm) covers:
  - precision-only and precision/scale casts, positive and negative;
  - a column of values, text, float8 and int sources;
  - the CREATE TABLE AS column type (`numeric(3,0)`);
  - the overflow and infinity errors with their DETAIL;
  - a `-Infinity` insert into a numeric(3) column.

  11 of its checks fail on HEAD.
- Regress against a HEAD binary, 11 cases: numeric 864→857 (inventory
  updated); no other change.
- Gates:
  - units;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm;
  - TPC-DS fire set (99/99 match, no plan changed).

## Left open

- A negative scale (`numeric(3,-1)`, PG 15+) is a syntax error in goopg
  (M0150-0077).
- `numeric(3)[]` in a cast is a syntax error (M0150-0066).
