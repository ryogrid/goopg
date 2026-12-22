# An ordered subquery exposes no partial paths (P0-E27)

Status: done 2026-12-15.

## Problem

With parallel plans forced, goopg planned

    select md5(array_agg(ten)::text)
      from (select ten from tk where unique1 < 15000 order by unique1) ss

as `Finalize Aggregate → Gather → Partial Aggregate → Parallel Index Scan`.
Each worker aggregated its own share, so `array_agg` lost the subquery's order.
The same query with `order by unique1 desc` failed outright: "backward index
scan … parallel probe is not supported". PG plans a plain
`Aggregate → Index Scan`.

PG never splits work above such a subquery. `grouping_planner`
(src/backend/optimizer/plan/planner.c) copies partial paths into a subquery's
`final_rel` only from `current_rel`. After `create_ordered_paths` (ORDER BY)
and the LIMIT step, that rel has no partial paths, and `limit_needed` blocks
them too. A subquery with ORDER BY, LIMIT or OFFSET therefore offers the outer
query no partial paths. Its own body may still run a Gather Merge inside it.

## Changes (internal/optimizer)

- `InitPlanCharge.partialWall` (initplancharge.go), with `markPartialWall` /
  `partialWallAt`.
  - `planSubqueryRangeVar` sets it on the top node of a FROM subquery for
    which `subqueryHasNoPartialPaths` holds: ORDER BY, or a LIMIT/OFFSET that
    `limit_needed` counts (`parserLimitNeeded`: LIMIT ALL/NULL and OFFSET 0
    do not).
  - It is also set on the SubqueryScan wrapper when one is built.
  - The mark lives on the subquery's own top node because the trivial
    SubqueryScan strip removes the wrapper before the parallel post-pass
    runs. `InitPlanCharge` is embedded in every node type that can be that
    top (Project, Sort, scans, Join, Filter, SubqueryScan), and shallow
    copies keep it.
- `drivingScan` (parallel.go), the walk every parallel producer uses to find
  the relation workers partition, returns nil at a wall. As a result:
  - the upper-rel split (`addPartialAggSplitPath`) and the post-pass
    `findPartialSubtree` both refuse to split above the subquery;
  - a Sort-rooted subquery can still be parallelised inside, below its top
    (`Aggregate → Gather Merge → Sort → Parallel Seq Scan`, PG's plan for the
    seq-scan case).

## Verification

- The repro's plans and `array_agg` / `string_agg` digests are identical to
  PG 18.3. A wider probe also matches: Sort-rooted subquery, LIMIT, OFFSET 0,
  an ordered subquery joined to a table, and an unordered subquery, which
  still splits.
- `TestPort_OrderedSubqueryAggregateKeepsOrder` compares six digests and sums
  with the PG 18.3 arm under forced parallel settings and checks that goopg
  plans no Partial Aggregate. It fails on HEAD's sources.
- Regress against a HEAD binary, 13 cases (select_parallel, write_parallel,
  arrays, aggregates, subselect, limit, window, partition_aggregate,
  groupingsets, …): no change.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep (99/99 plan shapes the same),
  TPC-DS fire set (99/99 PLAN-PARITY match, no plan changed).

## Left open

- PG also gives no partial paths above a subquery whose top is grouping,
  DISTINCT or window processing (their upper rels' partial paths stay
  internal). goopg already refuses those through `terminatesPartial` and the
  unmarked-Aggregate wall, but not through this mark. Recorded in the deferral
  ledger.
- A parallel backward index scan errors in the executor (M0150-0058). This
  change avoids the shape here; other plans could still reach it.
