# RowDescription table OID and column number (M0149-0001h1a40)

Status: accepted (2026-12-23)

## Problem

PG's RowDescription carries each field's origin, `resorigtbl` and
`resorigcol` (printtup.c). These are set during parse analysis by
markTargetListOrigins (parse\_target.c) and read by libpq's `PQftable` /
`PQftablecol`, which client libraries use to map result columns back to
tables. goopg sent 0 / 0 for every field.

## Design

- `optimizer.SchemaColumn` gains `OrigTable` / `OrigCol`.
- `target_origins.go` ports markTargetListOrigins over the parsed SELECT,
  which is where PG applies it:
  - a table, view, materialized view or foreign table in FROM is the origin.
    A view counts as a relation at parse time; the rewriter has not expanded
    it yet.
  - a subquery or CTE reference takes the origin from its own target list.
    Column-alias lists rename a column but keep its origin.
  - a USING / NATURAL join (expandRTE over a join RTE) lists its merged
    columns first. A merged column's origin is the left input's for INNER
    and LEFT joins, the right input's for RIGHT, and none for FULL, whose
    alias variable is a COALESCE (buildMergedJoinVar).
  - `*`, `rel.*` and plain column references are resolved. Any other
    expression, a set operation, VALUES or a table function has no origin.
- `stampTargetOrigins` runs at the end of `planWithRtableSize` for a SELECT.
  It writes the origins onto the plan root's output schema, but only when
  they match its visible columns one for one. Anything else keeps 0,
  as before.
- The four RowDescription builders copy the origin into
  `FieldDescription.TableOID` / `ColumnAttNum`: simple query, extended
  Describe, extended Execute, and cursor FETCH. Cached plans keep the
  stamped schema.

## Verification

- A libpq probe (`PQftable` / `PQftablecol`) against PG 18.3 covers 21
  queries: `*`, expressions, `rel.*`, joins (ON, USING, LEFT / RIGHT /
  FULL, NATURAL, CROSS, comma), a view, a subquery with an alias list, a
  CTE, a UNION, GROUP BY, VALUES, a scalar subquery, ORDER BY / LIMIT and
  DISTINCT. It matches over the simple protocol, the extended protocol and
  a cursor FETCH, except for two goopg defects recorded below.
- Test: `TestTargetListOrigins`.

## Resolved since

- `select a from t1 natural join t2` resolves `a` to the merged column, as in
  PG (M0150-0125, fixed by P16-7's analyzer.JoinColumns). Its origin is the
  left input's column for an inner or LEFT join, the right input's for RIGHT,
  and none for FULL (a COALESCE); TestTargetListOrigins pins the NATURAL cases.

## Not done

- A column after a dropped one reports goopg's renumbered attnum: goopg
  rewrites the table on DROP COLUMN and keeps no `attisdropped` row (ledger,
  M0149-0105). The origin agrees with goopg's own `pg_attribute`.
- RETURNING lists: PG also marks their origins (transformReturningList); a
  DML statement's RowDescription still sends 0.
