# A cast to interval is an interval operand (M0149-0001h1a43)

Status: done 2026-12-16.

## Problem

On a timestamp column, `ts + '1 s'::interval`, `ts - '1 s'::interval`,
`ts + cast('1 day' as interval)` and `'1 s'::interval + ts` all failed with
`operator + requires numeric operands`. PG 18.3 returns the timestamp. The
same happened with timestamptz, a typed literal (`timestamp '2020-01-01' +
'1 s'::interval`) and an interval column of a subquery whose value is such a
cast. `ts + interval '1 s'` worked.

The second symptom in the filing, a result printed with `.000000`, was already
gone at HEAD: both `ts + interval '1 s'` and `date_trunc('hour', ts)` print
PG's text.

## Cause

`internal/parser/analyzer` types a CastExpr as `unknown`. This is a v0
shortcut that lets comparisons pass without a type lattice. Casts to `date`
were the only exception (M0146-0040).

So `timestamp + unknown` matched none of the date/time arms and fell into the
numeric-operand check, which raised 42804. The interval literal
`interval '1 s'` is an IntervalLit, which the analyzer already typed as
interval.

## Change

`analyzeExpr`'s CastExpr arm returns `interval` for a cast to interval
(unqualified or `pg_catalog`), next to the date exception. The existing
timestamp ± interval, interval ± interval and interval × number arms then
apply.

When an interval operand reaches the numeric-operand check anyway (for
example `interval + integer` or `interval - timestamp`), the analyzer now
raises PG's 42883 `operator does not exist: interval + integer` with
oper_select_candidate's HINT. Before, it raised goopg's 42804 wording, the
same for the literal form. `operandTypeDisplayName` names an integer literal
that fits in int4 `integer` (make_const). The analyzer itself types every
integer literal as int8.

## Verification

- `TestPort_TimestampPlusIntervalCast` (PG 18.3 arm) covers:
  - casts on both sides;
  - CAST();
  - fractional intervals;
  - pg_typeof;
  - timestamptz, date and time;
  - a subquery interval column;
  - comparisons;
  - interval-only arithmetic;
  - an aggregate;
  - the three 42883 errors.

  It fails on HEAD's analyzer.
- Regress against a HEAD binary, 16 cases: horology, interval, window,
  timestamptz, timestamp, date, time, timetz, misc_functions, expressions,
  rangetypes, multirangetypes, partition_prune, partition_join, test_setup,
  plus brin_multi, which timed out on both. All unchanged.
- Gates: units (with parser and analyzer packages), tpch-spotcheck,
  tpcds-sf025 sweep.

## Left open

- Every other cast target is still `unknown` in the analyzer. So
  `'1 day'::interval + 'abc'::text` reaches the executor, and `ts + 1` keeps
  goopg's 42804 text where PG raises 42883 (ledger: general cast typing).
- EXPLAIN prints an interval literal as `''::interval` (M0150-0070).
