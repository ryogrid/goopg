# Result types and labels that differ from PG 18.3 (M0149-0001h1a41)

Status: in progress (2026-12-23), slice 1

The task lists result types (RowDescription type OIDs, `pg_typeof`) and
column labels where goopg differs from PG. Re-probed on 2026-12-23 against
PG 18.3 with psql `\gdesc`; `generate_series(1,1)`, `max(varchar)` and
`nullif(varchar, …)` already matched.

## Slice 1 (landed)

- Functions returning `name` (pg\_proc prorettype 19): `current_user`,
  `session_user`, `user`, `current_role`, `current_schema()`,
  `current_catalog` and `current_database()` are typed `name` in the
  planner's `exprType`. They used the text fallback before.
- Overload result types:
  - `abs` returns its argument's type: int2 / int4 / int8 / float4 /
    float8 / numeric. An integer literal is int4 when it fits.
  - `gcd` / `lcm` resolve like `mod`, with no int2 overload.
  - `div` is numeric.

  All four were typed int8 before.
- Labels: `targetMeta` applies FigureColnameInternal's CASE and COLLATE
  arms to the parsed expression (`parser.FigureIndexColname`), not to the
  expression it folds into. `case when true then vc end` is `case`, and
  `vc collate "C"` is `vc`. Before, they were `vc` and `?column?`.

Verification: the probe is identical to PG for these items. Regress against
a HEAD build: collate 149 → 148, which is now also the inventory figure.
int2, int4, int8, float4, float8, numeric, case, select, privileges,
rowsecurity, name, aggregates and strings are unchanged.

## Still open on the task

- `select wt from wt` is `record`; PG gives the rowtype. The RowExpr now
  carries RowTypeOID (M0149-0001h1a36), but the wire type does not use it
  yet.
- A `wdom[]` column is `integer[]`; PG gives `wdom[]`.
- Typmods: a UNION keeps the left branch's typmod, where PG gives -1 when
  the branches differ. `array[vc]` and `array[nu]` drop the element
  typmod, which PG keeps.
- Catalog stubs: pg\_proc.proname / provolatile, and pg\_attribute
  attoptions / attfdwoptions / attmissingval, are typed text.
- ORDER BY / DISTINCT on a void column succeed. PG raises 42883 "could not
  identify an ordering / equality operator", and does so for every type
  that has no btree opclass, not only void.
