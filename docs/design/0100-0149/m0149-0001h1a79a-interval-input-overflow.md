# Interval input overflow raises instead of wrapping (M0149-0001h1a79a)

Status: done 2026-12-16.

## Problem

- `select interval '2147483647 years 1 decade'` returned `9 years`. PG 18.3
  raises 22015 `interval field value out of range: "2147483647 years 1
  decade"`.
- `'0.1 millennium 2147483647 months'` returned `-178956970 years -9 mons`.
- The same happened for every overflow case in interval.sql's overflow
  block: free-form and ISO 8601 input, `ago`, and year-month fields.
- Cases PG reports as 22008 `interval out of range` (a year/month total too
  big for the month field) either wrapped or raised 22007
  `invalid input syntax`.

## Cause

goopg's decoders (`decodeIntervalFields`, `decodeISO8601Interval`,
`IntervalUnitToParts`) accumulated straight into int32 months and days, and
int64 microseconds, with unchecked arithmetic. Every failure was a single
`ok=false`, which callers reported as bad syntax.

PG's DecodeInterval / DecodeISO8601Interval (datetime.c) instead fill a
`struct pg_itm_in`: years, months and days as int32, microseconds as int64.
They do it through AdjustYears, AdjustMonths, AdjustDays, AdjustMicroseconds
and the Fract variants, each of which refuses an overflowing step with
DTERR_FIELD_OVERFLOW. interval_in reports that as DTERR_INTERVAL_OVERFLOW
(22015). itmin2interval then folds years×12 + months and raises 22008 when the
total is outside int32. interval_in tries the ISO 8601 decoder only after
DTERR_BAD_FORMAT.

## Change

`internal/parser/interval_accum.go`:

- `itmAccum` is `pg_itm_in`, with ports of the Adjust\* helpers, AGO's
  INT_MIN-guarded negation and itmin2interval.
- `IntervalStatus` distinguishes OK, BadFormat, FieldOverflow and
  OutOfRange; `IntervalInputError` renders interval_in's code and message.

`internal/parser/interval.go`:

- `decodeIntervalAccum`, `decodeISO8601IntervalStatus` and
  `ParseIntervalBodyStatus` accumulate through `itmAccum`. The old boolean
  functions wrap them.
- strtoi64's ERANGE is a field overflow (`integerFieldOverflows`).
- The year-month field (`parseYearMonthField64`) treats a month part outside
  0..11 and an overflowing year×12 + month as field overflow, as PG does.
- ParseISO8601Number's |val| > 1e15 is a field overflow.
- `IntervalUnitToParts` is overflow-checked.

Parser: `buildIntervalLit` and the legacy literal path leave an overflowing
body to interval_in at run time, through the cast the grammar already builds.
The error then quotes the whole literal and carries the string's position.

Executor: every interval input error site reports through
`intervalInputExecError` (the cast, the codec, array elements, the btree key
and the qualified literal). `justify_days` gained interval_justify_days' month
overflow check, and all three justify functions pass infinite intervals
through unchanged.

## Verification

- `TestPort_IntervalInputOverflow` (PG 18.3 arm, 24 statements) covers:
  - free-form, ISO, year-month and `ago` overflow;
  - years×12 + months total overflow;
  - boundary values that must still be accepted;
  - justify_days;
  - the text-to-interval cast.

  22 of its checks fail on HEAD. The SQLSTATEs also match PG: 22015, 22008
  and 22007 for `1-2x`.
- `TestIntervalCastFromStringInvalidSyntax` now expects 22015 for `1-12`,
  `1-13` and `1--2`, as PG 18.3 raises.
- Regress against a HEAD binary, 11 cases: interval 570→259 (inventory
  updated); no other case changed.
- Gates:
  - units;
  - parser tests;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm.

  Out of the fire set's scope.

## Left open

- `make_interval` does not exist (M0150-0074). Four of the overflow block's
  statements call it.
