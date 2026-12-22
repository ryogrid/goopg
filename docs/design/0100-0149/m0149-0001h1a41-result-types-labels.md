# Result types and labels that differ from PG 18.3 (M0149-0001h1a41)

Status: in progress (2026-12-23), slices 1–3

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

## Slice 2 (landed)

- The pg\_proc view (`internal/initdb/pg_proc_view.go`) types `proname` as
  `name` and `provolatile` / `prokind` as `"char"`, as PG's pg\_proc does. It
  used text for all three.
- The view's rows are rendered from strings, so only the column type changes.
- Verification:
  - `\gdesc` and value queries (equality, LIKE, DISTINCT / ORDER BY, GROUP BY,
    concatenation) are identical to PG 18.3.
  - The pg\_dump and psql port tests pass.
  - Regress against a HEAD build is unchanged: opr\_sanity 104, type\_sanity 20,
    misc\_functions 186, create\_function\_sql 39, create\_procedure 29,
    psql 215, polymorphism 672, rangefuncs 796.

## Slice 3 (landed)

- `pg_typeof` of an array kept only the element type: `int[]` reported
  integer and `en[]` reported en.
  - The planner keeps an array column's element type in `Type.Name`, with
    `IsArray` set.
  - `pgTypeofDisplayName` now prints the element's name followed by `[]`.
  - `pgTypeofOIDForName` resolves `element[]` to the element's typarray:
    the built-in array table for a built-in element, or the registry's
    ArrayOID for a user element (`userTypeArrayOID`).
- Verification: probes match PG for int[], text[], enum[], a subscript and
  `array[1,2]`. Test: `TestPgTypeofArrayColumns`.
- Regress: arrays 680 → 675 in the inventory (the int2vector[] and
  oidvector[] pg\_typeof lines). The other 8 pg\_typeof cases are
  unchanged against a HEAD build: aggregates, domain, identity,
  polymorphism, rangefuncs, sqljson, subselect, with.

## Still open on the task

- `select wt from wt` is `record`; PG gives the rowtype. The RowExpr now
  carries RowTypeOID (M0149-0001h1a36), but the wire type does not use it
  yet.
- Domain columns:
  - A `wdom[]` column's wire type is `integer[]`; PG gives `wdom[]`, an
    array over a domain being a real array type. printtup sends the base
    type only for a scalar domain.
  - `pg_typeof` of a domain column prints the base type; PG prints the
    domain.
  - `y[1]` of a `vdom[]` column drops the base typmod.
  - The cause: planner column types carry only the resolved base type.
    `Column.DeclaredTypeName` would have to reach the scan schema and
    ColumnRef, without leaking into derived expressions, where PG gives the
    base type (`x + 1` is integer).
- `pg_typeof(array[[1]])` is text; PG gives integer[].
- Typmods: a UNION keeps the left branch's typmod, where PG gives -1 when
  the branches differ. `array[vc]` and `array[nu]` drop the element
  typmod, which PG keeps.
- Catalog stubs: pg\_attribute attoptions / attfdwoptions /
  attmissingval are typed text. Their column lists also drive the
  pg\_attribute heap encoding (pgAttributeColumnsPG18, catalog/codec.go), so
  retyping them is a storage change: text[] and anyarray varlena in the
  physical tuple.
- ORDER BY / DISTINCT on a void column succeed. PG raises 42883 "could not
  identify an ordering / equality operator", and does so for every type
  that has no btree opclass, not only void.
