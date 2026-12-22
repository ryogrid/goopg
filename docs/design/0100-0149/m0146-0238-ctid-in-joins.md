# `ctid` above joins, windows and semi joins (M0146-0238)

Status: done 2026-12-16.

## Problem

    select a.ctid, b.ctid from a join b using (id)

returned NULL for both columns; PG 18.3 returns each row's TID. Related
symptoms:

- `select ctid from (select * from a limit 5) s` returned values. PG raises
  42703 because a subquery has no ctid.
- `select ctid from a, lateral (select 1) l` raised "ambiguous". PG resolves it
  to `a`.
- `lag(ctid)`, `partition by ctid` and a run condition over ctid read NULL in a
  WindowAgg.
- `select ctid from a where id in (select id from b)` and the EXISTS form read
  NULL once the sublink became a semi join.

M0150-0060 (`wb.ctid` above a LEFT JOIN) is the same defect.

## Cause

A `*CTIDExpr` reads the block/offset that the heap scan stamps into its own
slot (`MaterializedSlot.hasCTID`). That side channel belongs to one scanned
row. A join's merged row, a WindowAgg's buffered rows and a semi join's output
do not carry it.

`resolveColumnRefAt` (planner) and the analyzer's column lookup also bound
`ctid` to any range entry, not only to relations.

In PG, ctid is system attribute -1 of an RTE_RELATION. The scan emits it as a
Var like any other column, and joins and windows pass it up unchanged.

## Change

`internal/optimizer/ctidcolumn.go`:

- `statementCtidNeed` decides, per statement whose FROM clause is being
  planned, which relations need a ctid column. The decision is kept on
  `rtableScope.ctid` and restored after nested statements.
  - Any qualified or bare `ctid` reference counts, including one inside a
    sublink. A reflection walk finds them, because the needed-column collector
    declines LATERAL and other shapes.
  - A statement that is one plain relation scanned directly (no join, no window
    stage, no WHERE sublink that a pull-up may turn into a join) needs none.
    Its `ctid` keeps the side channel, so its index paths and plan are
    unchanged.
  - A sublink body planned for splicing into its parent's join
    (`bindPulledBodyScope`) is never treated as a single scan.
- `wrapWithCtid` wraps such a base-table scan in a Project that appends the
  scanned row's ctid as a trailing `tid` column. The binding records the
  column's offset in `rangeBinding.ctidColIdx`.
- `resolveCtidForBinding` resolves `rel.ctid` or a bare `ctid` to that column
  (or an OuterColumnRef to it). Without the column, it falls back to the side
  channel.
- `bindingHasCtid` (planner) and `scopeRelHasCtid` (analyzer) bind ctid only to
  a relation: not a FROM subquery, view, CTE, function or VALUES list.

## Verification

- `TestPort_CtidAboveJoinsAndWindows` covers:
  - the filed repros;
  - LATERAL;
  - lag and PARTITION BY over ctid;
  - a run condition over ctid;
  - IN and EXISTS semi joins;
  - a correlated `t.ctid` inside a sublink;
  - a join on `a.ctid = b.ctid`;
  - min/max and GROUP BY over a joined ctid;
  - a LEFT JOIN's nullable side;
  - the 42703 cases (a subquery, a view, a function).

  It matches the PG 18.3 arm and fails on HEAD's sources.
- Regress against a HEAD binary, 29 cases:
  - tidscan 63→50, tidrangescan 71→58, merge 421→418.
  - join 2574→2575 is not this change. The unmatched rows of a Hash Right Join
    come out in either order on both binaries (M0150-0065).
- Gates:
  - units;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm (24/24 values identical);
  - TPC-DS fire set (99/99 match, no plan changed).

## Left open

- Some cases still read NULL; they are filed as M0150-0064:
  - a partitioned or inheritance relation in a join (its Append has no
    per-leaf ctid column);
  - the other relation's ctid in `UPDATE … FROM` / `DELETE … USING`;
  - `(select t.ctid)` over a single scan;
  - virtual catalogs.
- EXPLAIN VERBOSE prints the appended column unqualified (`ctid`, not
  `a.ctid`). The scans do not list it, and a node above the join keeps the
  other columns because CTIDExpr vetoes narrowing (ledger).
- A wrapped scan has no index paths. This only affects joins that read ctid.
- `xmin`, `xmax`, `cmin` and `cmax` are still M0146-0239. The same column
  mechanism can carry them.
