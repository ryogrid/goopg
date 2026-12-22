# Array element typmods and CREATE TABLE AS column typmods (M0149-0001h1a46)

Status: done 2026-12-16 (task closed in fix_plan by the follow-up commit).

## Problem

Array columns:

- `create table t (a varchar(5)[]); insert into t values ('{123456}')`
  succeeded on goopg. PG 18.3 raises `value too long for type character
  varying(5)`.
- `numeric(4,1)[]` stored `{1.26,2.34}` unrounded; PG stores `{1.3,2.3}`.
- `char(3)[]` stored `{a,bb}` unpadded; PG stores `{"a  ","bb "}`.
- The same happened on UPDATE (whose RETURNING showed the unrounded value),
  on COPY, and in a `d5[]` column over a varchar(5) domain.

CREATE TABLE AS:

- `create table c as select 'abc'::varchar(5) a, 1.26::numeric(4,1) b,
  'x'::char(3) cc` made columns `character varying`, `numeric` and the
  one-byte `"char"`.
- PG makes them `character varying(5)`, `numeric(4,1)` and `character(3)`, and
  enforces those typmods on later inserts.

## Cause

- `encodeArrayValuePGCtx` encoded each element from its text without the
  column's typmod. PG's array_in calls the element type's input function with
  the column typmod for every element (arrayfuncs.c ReadArrayStr →
  InputFunctionCallSafe). goopg's per-column coercion stage, which applies
  scalar typmods before the row is stored, skipped array columns entirely.
- `execCreateTableAs` built each column as `catalog.Type{Name: …}`, dropping
  the expression type's Args and IsArray. A bare-keyword char(n) is Name
  `char` plus its length, so without the length it became the one-byte
  `"char"`. PG's createas.c builds each ColumnDef from exprType and
  exprTypmod.

## Change

`internal/executor/codec_array.go`:

- `applyArrayElemTypmod` applies the element typmod to one element text,
  reusing the scalar column code:
  - `coerceTextLikeDatum` for varchar(n) and char(n): trailing-space trim,
    22001, padding;
  - `applyNumericTypmod` for numeric(p,s): round_var and the 22003 overflow.

  `encodeArrayValuePGCtx` runs it on every non-NULL element when the column
  has a typmod, so every write path (INSERT, UPDATE, COPY, MERGE) gets it.
- `coerceArrayTextTypmod` re-renders a one-dimensional array literal with the
  coerced elements. It leaves nested or bounds-decorated literals to the
  codec.

`internal/executor/operators_storage.go`: the per-column coercion stage calls
`coerceArrayTextTypmod` for an array column. The row then holds the stored
elements, which is what RETURNING and triggers see. The codec reapplies the
typmod; doing it twice is harmless.

`internal/executor/operators_ddl.go`: `execCreateTableAs` keeps each column's
typmod (`ctasColumnTypmod`) and array flag. Interval Args are not carried,
because an interval cast typmod is packed differently from a column's
(parser `castType.ivCol`).

## Verification

- `TestPort_ArrayElementAndCTASTypmods` (PG 18.3 arm) covers:
  - INSERT, UPDATE … RETURNING, the array-constructor form and COPY;
  - a domain-array column;
  - CTAS format_type, enforcement and padding;
  - CTAS over a table with varchar, numeric, char and varchar[] columns.

  13 of its checks fail on HEAD's sources.
- Regress against a HEAD binary, 20 cases: arrays 749→748 (inventory
  updated); no other case changed.
- Gates:
  - units;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm (values identical).

  Out of the fire set's scope.

## Left open

- CTAS loses timestamp(p) / timestamptz(p) precision and interval range
  qualifiers. The planner's output schema carries no Args for them
  (M0150-0071).
- A cast to `varchar(5)[]`, a typmod followed by `[]`, is a syntax error
  (M0150-0066).
- The domain-array error carries no LINE position, and a COPY element error
  has no CONTEXT line. Both come from the codec, which has no statement
  position (ledger).
- Multi-dimensional array literals get the typmod in the codec only, so a
  RETURNING row shows them before coercion.
