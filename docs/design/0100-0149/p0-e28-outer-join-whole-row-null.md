# A whole-row reference to an outer join's NULL side is NULL (P0-E28)

Status: done 2026-12-15.

## Problem

    select wa.a, wb, wb is distinct from null from wa left join wb on wa.a = wb.a

For the unmatched row, PG 18.3 gives `wb` = NULL and `is distinct from null` =
false. goopg gave `(,)` and true, and `count(wb)` counted the unmatched row.
PG's whole-row Var is nulled by the outer join (varnullingrels), so the join's
null extension makes the composite itself NULL. A real row whose fields are all
NULL stays `(,)`.

goopg builds a whole-row reference as a `RowExpr` of the relation's columns,
evaluated above the join. Its only NULL test was `NotNullElem` (M0146-0047),
which uses a NOT NULL column as the witness and so fails for tables that have
none. The executor could not tell an outer join's padding from a real row with
NULL fields.

The probe found a second bug: a whole-row reference to a FROM subquery
(`… left join (select a, b from wb) s …  select s`) printed `(1,)` for a matched
row. Column `b` was narrowed away because the needed-column sets did not count
a bare subquery alias as reading the subquery's columns.

## Changes

- `internal/executor/datum.go`: `flagNullExtended`, `nullExtendedDatum` and
  `IsNullExtended`. The value is still `KindNull` (`IsNull` is true), with a
  flag bit no other code reads.
- `nullRow` (operators_join_agg.go), the padding every outer join emits for its
  missing side, fills that marked NULL:
  - hash join, through lazyNullLeft/Right;
  - the merge, nested-loop and lateral streams;
  - the NL join.
- `evalRowExpr`: a whole-row reference whose fields are all marked NULLs is
  NULL. A real all-NULL row keeps `(,)`.
- `internal/optimizer/pathindexonlyneed.go` `expandWholeRowColumnNames`: a
  derived table named bare, pulled up or not, now adds every column of its
  body's own FROM tables to the needed and output sets. This over-keeps, which
  is the safe direction.

## Verification

- `TestPort_OuterJoinWholeRowIsNull` compares six queries with the PG 18.3 arm
  under default settings and with only hash, only merge, or only nested-loop
  joins.
  - Covered: LEFT, RIGHT, FULL and LATERAL joins; count over whole rows; a
    subquery alias; and a real all-NULL row that must stay `(,)`.
  - It fails on HEAD's sources.
- Regress against a HEAD binary, 14 cases: partition_join 1879→1871. The
  removed lines are exactly its `(,,)` rows. Nothing else changed; `join` times
  out on both binaries.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep (99/99 plan shapes the same),
  TPC-H acceptance arm (values identical), TPC-DS fire set (99/99 match, no
  plan changed).

## Left open

- The mark lives on in-memory Datums. A row that spills to disk between the
  join and the whole-row reference loses it, and prints `(,)` again. Recorded
  in the deferral ledger.
- Found while probing, filed:
  - M0150-0059: `row_to_json` does not exist.
  - M0150-0060: `rel.ctid` of a joined relation reads NULL above the join.
  - M0150-0061: ORDER BY on a composite value sorts it as text.
