# A whole-row reference is of the relation's rowtype (M0149-0001h1a36, part 1)

Status: accepted (2026-12-23), slice 1 of M0149-0001h1a36

## Problem

In PG, `SELECT pg_typeof(t) FROM t` names the relation's composite type
(`t`, or `s2.t` when the schema is off search\_path). The same holds for
`t.*`, for a view, and for a grouped `GROUP BY t`. PG's whole-row Var has
`vartype = reltype` (makeWholeRowVar). A row constructor `ROW(…)` and a
derived table's row stay `record`.

goopg printed `text` for all of these cases. Two things caused it:

- The planner resolved a whole-row reference to a `RowExpr`, and
  `exprType(RowExpr)` answers `record`.
- The executor's `pgTypeofOIDForName("record")` fell back to text.

## Design

- `optimizer.RowExpr.RowTypeOID` carries the relation's rowtype. It is set
  in three places:
  - `resolveWholeRowAt`, from the binding's table;
  - `expandQualifiedStarToRowExpr`, when `rel.*` matches exactly one
    binding;
  - the view branch of the FROM planner, which copies the view's own
    `RowTypeOID` onto the binding's synthesised table, because the view body
    is planned as a subquery.
- `foldPgTypeof` folds such an argument to an `IntegerConst` holding the
  type OID. The executor's two `pg_typeof` fast paths return that OID, which
  the wire layer renders with regtype visibility (`RegtypeName`).
- After an aggregate, the post-aggregate resolver re-resolves a bare
  ColumnRef argument against the pre-aggregation context. Only the type is
  read there.
- `pgTypeofOIDForName("record")` returns RECORDOID (2249). Other
  format-type names are not mapped: mapping the polymorphic pseudo-types
  printed `anyarray` where PG prints the actual argument type (regress
  polymorphism went 672 → 719). That gap is filed as M0150-0119.

## Verification

- A probe against PG 18.3 is identical for: a table, `t.*`, a view, a
  derived table, a CTE, a join, `GROUP BY x`, a path-visible schema and an
  off-path schema, `ROW(…)`, and the `::oid` round trip.
- `TestWholeRowPgTypeofIsTheRelationRowtype` covers these cases.
- Regress, compared with a HEAD build: rowtypes 439, polymorphism 672,
  alter\_table 587, create\_view 1161, subselect 618, with 1240,
  plpgsql 1196, json 1133, jsonb 2424, returning 331, select\_into 31, all
  unchanged.

## Not done (still on M0149-0001h1a36)

- Array type names do not follow makeArrayTypeName's collision rule. With a
  table `_x` already present, a table `x` gets the array name `_x`, a
  duplicate in the namespace, where PG uses `_x_1`. The reverse order
  (moveArrayTypeName) is also not handled. Every user type kind derives
  `"_" + name` on the fly.
- TOAST relations and view rules take no OIDs from the shared counter, so
  later user OIDs differ from PG's.
- The wire RowDescription type of a whole-row column is a separate task
  (M0149-0001h1a40).
