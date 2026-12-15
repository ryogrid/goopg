# An integer IN a list of quoted literals compares numbers (P0-E10)

Status: done 2026-12-15.

## Problem

`y IN ('02000', ' 2001')` matched no row when `y` is an integer, and
`y NOT IN ('02000', '+2001')` kept rows PG drops; `y = '02000'` was right.
PG resolves an IN list at parse time (`transformAExprIn` → select_common_type
→ coerce_to_common_type), so each quoted literal goes through int4in:
leading zeros, surrounding spaces, a sign, `_` separators and 0x/0o/0b
prefixes are all the same number.

goopg types a quoted literal as `unknown` and coerces it at run time. The `=`
path did that through compareDatum → promoteCrossKind → tryParseStringAs, but:

- `compareEq`, which every IN / NOT IN / `= ANY` / `<> ALL` / row-IN loop uses,
  had an integer↔string arm that compared `fmt.Sprintf("%d")` with the literal's
  text;
- `tryParseStringAs` read integers with `strconv.ParseInt`, which rejects
  spaces, a leading `+` with spaces, `_` and the base prefixes.

## Changes (internal/executor)

- `compareEq`: the integer↔string arms are gone. The pair now reaches the
  existing cross-kind arm, which uses compareDatum; a literal that does not
  parse is not equal, as before.
- `tryParseStringAs` (KindInt): parses with `parseIntegerInput(s, "bigint", 64)`,
  the int8in port the `::int8` cast already uses.
- `inListConst.coercedItems`: now also coerces a literal list for an integer
  operand, since compareEq's integer arm is compareDatum now; the hash and loop
  paths agree.

## Verification

- Repro (`analysis/p0e10/int-in-literal-repro.sql`) identical to PG 18.3 for
  the VALUES queries. The tpcds query needs a TPC-DS table.
- `TestPort_IntegerInUnknownLiterals` (PG 18.3 arm and goopg arm) covers:
  int4, int8 and int2 columns; IN and NOT IN, including a 21-item list; row-IN;
  a mixed list; `_` and base prefixes.
  - All 9 checks fail on HEAD's sources.
  - Either half of the fix alone (compareEq, or the integer coercion of the
    list) makes them pass.
- Regress against a HEAD binary, 38 cases (int2/int4/int8, numeric, strings,
  select, join, subselect, arrays, aggregates, partition_prune, …): no
  change, apart from plpgsql moving within its known flapping range.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep, TPC-H acceptance arm
  (24 MATCH, values identical to arm-p0e9).

## Left open

PG raises `invalid input syntax for type integer` at parse time for a list
item that is not an integer. Examples: `a IN ('1.0')`, `a IN ('abc')`, and
`a IN (SELECT '08')`, which is `integer = text` (42883). goopg treats these as
not equal. Filed as M0150-0054.
