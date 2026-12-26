# Result types and labels that differ from PG 18.3 (M0149-0001h1a41)

Status: closed (2026-12-23), slices 1–9; residue filed as M0150-0131 to M0150-0135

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

## Slice 4 (landed)

- `pg_typeof` of a column declared over a domain printed the base type.
  - PG's Var carries the attribute's atttypid, which is the domain (or the
    domain's array type for a `d[]` column). goopg resolves the column's
    type to the base and keeps the domain spelling in `DeclaredTypeName`.
  - Name resolution (`resolveColumnRefAt`) now records the declared domain on
    `ColumnRef` / `OuterColumnRef` as `DomainTypeOID`, plus `DomainElemOID`
    for a domain-array column. `columnDomainTypeOID` looks the domain up in
    the column's table's database.
  - Only `pg_typeof`'s fold reads them (`declaredDomainTypeOID`):
    - a reference to the column gives the domain or the domain array;
    - one element (`c[1]`, `c[1][1]`) gives the domain;
    - a slice gives the domain array.
  - `Type` stays the base, which is what operators and functions see. PG
    coerces a domain to its base at an argument, so `a + 1` and `a::int`
    stay integer.
  - Grouped columns (`GROUP BY a`) re-resolve the argument against the
    aggregate's input, as the whole-row case already did.
- Verification:
  - Probes match PG for: plain, schema-qualified and array domain columns;
    subscripts and slices; `GROUP BY`; a correlated outer reference; a
    derived table; a join.
  - Test: `TestPgTypeofDomainColumns` (mutation-checked).
- Regress: domain 375 → 371 against a HEAD build (the dposinta lines); the
  inventory had 379 and now has 371. The 9 other pg\_typeof cases are
  unchanged.
- Found nearby: `select c[1] from it group by c` fails with "unsupported
  expression" (M0150-0127).

## Slice 5 (landed)

- Subscript and slice result types:
  - `exprType` returned a subscript's or slice's stamped `ReturnType`
    string. That string carries neither typmod args nor the array flag, so:
    - `f[1]` of a `varchar(3)[]` column typed as plain varchar;
    - the slice `f[1:1]` typed as the element `varchar`.
  - Both are now typed from the container, as PG's SubscriptingRef is
    (refrestype is the element for a fetch and the container for a slice;
    reftypmod is the container's typmod). Results:
    - `f[1]` is varchar(3), as are the vd2[] elements;
    - `f[1:1]` is varchar(3)[].
- RowDescription of a domain-array column:
  - printtup replaces only a domain by its base. A `d[]` column's type is
    the domain's array type, a real array type, so PG sends `wd2[]`; goopg
    sent `integer[]`.
  - The planner keeps the base array as the column type. The override rides
    on `SchemaColumn.DomainArrayOID`, which `stampTargetOrigins` sets from
    the column's origin (`colOrigin.domArray`, filled by
    `columnDomainTypeOID`).
  - It therefore follows the origin through derived tables, CTEs and join
    columns, including USING-merged ones.
  - The four RowDescription builders apply it with `setDomainArrayWireType`
    (OID, typlen -1, typmod -1).
- Verification:
  - `\gdesc` probes match PG for the cases above.
  - `TestDomainArrayWireTypeAndSubscriptTypes`; both halves mutation-checked.
  - Regress A/B over 19 cases (arrays, domain, plpgsql, polymorphism,
    json/jsonb, rowtypes, views and others): no line moved. psql's text
    output does not show RowDescription types.

## Slice 6 (landed)

- Multidimensional ARRAY constructors were typed as text.
  - The inner `[1]` of `ARRAY[[1]]` is itself an `array_construct`, so
    `exprType` appended a second `[]` (`int4[][]`), which no type name
    matches.
  - PG array types carry no dimension count: an ARRAY whose elements are
    arrays is a multidimensional array of the same array type
    (transformArrayExpr). `array_construct` now returns the element's type
    when the element is an array. This covers `ARRAY[[1]]`,
    `ARRAY[ARRAY[1]]` and ARRAY over an array column.
  - A subscript of a constructor typed as the first element, so
    `(ARRAY[[1,2],[3,4]])[1][2]` was `integer[]`. It is now the scalar
    element, as refrestype is.
- Verification: probes match PG (`pg_typeof` and `\gdesc`);
  `TestPgTypeofMultidimArrayConstructor` (mutation-checked). Regress A/B
  over 15 cases: identical diffs.
- Found nearby: array\_dims / array\_ndims / array\_length treat a
  multidimensional array as one dimension (M0150-0128).

## Slice 7 (landed)

- Sort and group operators (get\_sort\_group\_operators, parse\_oper.c):
  - ORDER BY without USING needs a default btree operator class.
  - DISTINCT, GROUP BY and a deduplicating UNION / INTERSECT / EXCEPT need
    an equality operator from a btree or hash class.
  - Otherwise PG raises 42883 "could not identify an ordering \| equality
    operator for type T". goopg sorted and deduplicated such values anyway.
- `sort_group_ops.go` holds PG 18.3's two sets, read off pg\_opclass:
  - No equality: void, point, box, circle, line, lseg, path, polygon, json,
    jsonpath, xml, pg\_snapshot, txid\_snapshot.
  - Hash equality only (no ordering): xid, cid, aclitem.
  - Types binary-coercible to one with a class (varchar, cidr, the reg\*
    types) are excluded, because GetDefaultOpClass accepts them.
  - An array follows its element.
- The checks are hooked at:
  - `checkSortUsing`, which every ORDER BY site already calls;
  - the GROUP BY resolution loop (position of the GROUP BY item as
    written);
  - the DISTINCT block;
  - the set-operation segment loop, for non-ALL segments (position of the
    leftmost arm's target).
- Verification:
  - Probes match PG's messages and carets, except `SELECT DISTINCT *`, where
    goopg has no target position to report.
  - `TestSortGroupOperatorRequired` (mutation-checked).
  - Regress A/B over 35 cases (the geometric types, json/jsonb/jsonpath, xml,
    xid, select\_distinct, union, groupingsets, window and others):
    identical diffs. The regress cases that expect this error do so for a
    composite or a CYCLE clause, which goopg does not check yet.
- Found nearby: M0150-0129 (`json::text::int` does not raise) and
  M0150-0130 (a VALUES column of point is typed text).

## Slice 8 (landed)

- Whole-row references in RowDescription:
  - `select t from t` was sent as record. PG sends the relation's rowtype,
    because the whole-row Var's vartype is the relation's reltype; a
    subquery's or CTE's whole row stays record.
  - The planner keeps `record` as the column type. The SchemaColumn
    override is generalized from DomainArrayOID to `WireTypeOID`, which
    covers a domain array and a relation rowtype.
  - `targetOrigins` sets `colOrigin.rowType` for a bare target name that is
    no visible column but a FROM item's alias, the fallback in
    transformColumnRef. `fromItemScope.rowType` is the table's or view's
    RowTypeOID, and 0 for a subquery, CTE or function.
  - `stampTargetOrigins` applies the override only while the output column
    is still `record`. The postmaster helper is now `setWireTypeOverride`.
- Verification:
  - `\gdesc` matches PG for a table, an alias, a view, a join member, a
    subquery and a CTE.
  - `TestWholeRowWireType` (mutation-checked).
  - Regress A/B over 14 cases: identical diffs.

## Slice 9 (landed)

- format\_type of time, timetz, timestamp and timestamptz and their arrays
  ignored the typmod: `timestamp(2)` rendered as plain `timestamp without
  time zone`.
  - It now renders the precision between the base name and the zone words,
    as timestamptypmodout / timetypmodout do, via `timePrecisionTypeName`.
  - This also corrects `\gdesc` and every catalog query that formats a
    column type. pg\_attribute already stored the typmod.
- An ARRAY constructor keeps its elements' common typmod: `array[v5]` is
  varchar(5)[], and `array[n]` is numeric(10,2)[].
- NULLIF is typed as its first argument coerced to the `=` operator's
  input, keeping that argument's typmod (exprTypmod's NullIfExpr arm):
  - varchar becomes text, because texteq relabels it;
  - cidr becomes inet;
  - char(3) and numeric(10,2) keep their typmods. The old code dropped
    them, on the mistaken belief that exprTypmod has no NullIfExpr arm.
- Verification: `\gdesc` probes match PG except the mismatched-typmod
  UNION. Tests: `TestFormatTypeOIDTimePrecision`, `TestArrayAndNullifTypmods`.
  Regress A/B over 25 cases (the time types, horology, create\_table,
  alter\_table, psql and others): identical diffs.

## Close-out

The items below are filed as their own tasks: M0150-0131 (typed expressions
on the wire), M0150-0132 (view columns over domains), M0150-0133 (set-op
typmods), M0150-0134 (pg\_attribute option columns, a storage change) and
M0150-0135 (composite and user-type sort/group checks, the CYCLE clause).

## Still open on the task

- Sort/group operator checks for composite types (record\_ops needs every
  column's operators: rowtypes' cantcompare case) and for user-defined
  types without an operator class; the caret for `SELECT DISTINCT *`; the
  CYCLE clause's equality check (with.sql).

- The wire type of a whole-row EXPRESSION (`coalesce(wr, wr)`,
  `array[wr]`) is record / record[]; PG gives the rowtype / its array.
  Only plain references carry the override.
- Domain columns:
  - The wire type of a domain-array expression that is not a plain column
    reference (`c[1:1]`, `coalesce(c, c)`) is still the base array; PG
    gives the domain array. Only origin-bearing columns carry
    DomainArrayOID.
  - A view column over a `d[]` column is sent as the base array, and its
    pg\_typeof prints the base. View columns carry no DeclaredTypeName.
  - `pg_typeof` of a view column over a domain column prints the base
    type. A view's columns are derived, so they carry no
    `DeclaredTypeName`.
  - `y[1]` of a `vdom[]` column drops the base typmod.
  - The cause: planner column types carry only the resolved base type.
    `Column.DeclaredTypeName` would have to reach the scan schema and
    ColumnRef, without leaking into derived expressions, where PG gives the
    base type (`x + 1` is integer).
- Typmods: a UNION keeps the left branch's typmod, where PG gives -1 when
  the branches differ (select\_common\_typmod). SetOp.Output() is the left
  arm's schema. Pinning a schema would disable ordered append, and a cast
  Project would change plan shapes.
- Catalog stubs: pg\_attribute attoptions / attfdwoptions /
  attmissingval are typed text. Their column lists also drive the
  pg\_attribute heap encoding (pgAttributeColumnsPG18, catalog/codec.go), so
  retyping them is a storage change: text[] and anyarray varlena in the
  physical tuple.
