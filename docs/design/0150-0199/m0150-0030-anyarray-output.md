# anyarray output (M0150-0030)

Status: done 2026-12-30.

## Problem

`pg_attribute.attmissingval` and `pg_statistic.stavalues1..5` (shown by
`pg_stats.most_common_vals`, `histogram_bounds`, ...) have the pseudo-type
`anyarray`. goopg's heap decoder leaves such a value as the ArrayType bytes
without their varlena header, in a string Datum. The output function treated
`anyarray` as plain text, so the raw bytes went to the client: an empty
field in psql, or `\x01` in older builds.

## PostgreSQL

`anyarray_out` is `array_out`. The element type comes from the array header
(`ARR_ELEMTYPE`), not from the column, and each element uses that type's
output function, under the session's settings (arrayfuncs.c).

## goopg

`outputFuncFor` (`internal/executor/output_text.go`) gives `anyarray` its own
kind, `outputAnyarray`. Its `append` calls `anyarrayOut`, so both the wire
(`RowOutput`) and casts to text (`OutputText`) use it. `anyarrayOut`:

- reads the element OID at offset 8 of the header;
- for a built-in element type, renders the canonical text with
  `array.RenderTextStyled`. It then passes that text through the
  element-array output function, which applies DateStyle, TimeZone and the
  other session settings;
- for an enum element, uses the enum's `ElemReader`;
- for an array element (an array column's fast default or statistics),
  reads each varlena element and renders it recursively as `array_out` does,
  for example `{"{1,2}"}`.

Any other element type (composite, range, domain over an array) falls back
to the old output. That is recorded in the deferral ledger.

The decoder is unchanged on purpose. `MissingValueFromCatalog` reads the
same raw bytes back at restart.

## Test

`TestPort_AnyarrayOutput`: attmissingval for int, text, date, numeric(5,2),
int[], an enum and timestamptz, the same under DateStyle German, the same
after a restart, and `pg_stats.most_common_vals` of a text[] column.
