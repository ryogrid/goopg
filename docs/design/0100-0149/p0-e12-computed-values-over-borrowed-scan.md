# Computed values over a borrowed scan keep their own bytes (P0-E12)

Status: done 2026-12-15.

## Problem

`SELECT substr(t, 2, 6), count(*) FROM gq GROUP BY 1` over a 60 000-row table
whose rows span many pages returned 60 000 rows but only 36 distinct keys.
Other shapes over the same table were wrong too:

- a merge join on `substr(t, 2, 6)` returned 147 429 992 rows instead of
  60 000 (342 237 in parallel);
- GROUP BY `upper(substr(...))` and `split_part(...)` lost keys.

The cause is the **scan borrow** (M0145-0008u). Under a node that copies what
it keeps (an aggregate, a Sort, a Gather worker, a hash build side), the seq
scan hands up its own reused row: cells whose bytes live in the scan's
per-page arena and carry its `ArenaID`. The keeping node detaches them with
`MaterializeArena`. A value *computed* from such a cell is different:

- `StringValue()` of an arena cell is an `unsafe.String` over the arena.
- A builtin that slices or returns it (substr, left, split_part, trim, upper
  of an unchanged string, …) wraps those bytes with `NewStringDatum`, so the
  result has `ArenaID` 0 while its `Buf` still points into the arena.
- `MaterializeArena` treats it as owned. Once the scan reuses the arena for a
  later page, the kept value changes.

## Changes (internal/executor)

The copy happens where a computed value enters a borrow chain. Making each of
the many slicing builtins copy would have been the alternative.

- `ownComputedValue` (operators.go): `MaterializeArena` for an arena-backed
  value, and a copy of the bytes of any other string or bytes value.
- `projectOp.copyComputed`: `markScanBorrowChain` sets it on every Project it
  passes through, so a Project between a borrowing root and the scan copies
  its computed targets (a plain column reference is passed as before and
  detached by the root). This covers Sort, Gather workers, hash build sides
  and aggregates above a Project.
- `aggregateOp.retain`: an aggregate that borrows its scan (`retainOwned`, set
  where `aggregateBorrowsScanRows` grants the borrow) evaluates its own group
  keys and aggregate arguments on the borrowed row. Every place it keeps such
  a value goes through `retain` and so through `ownComputedValue`:
  - group keys, in the hash, sorted and grouping-set paths;
  - min/max states;
  - ordered-aggregate rows;
  - partial-state transport.
  Without a borrow it is `MaterializeArena`, as before.

## Verification

- The repro (`analysis/p0e12/substr-group-key-repro.sql`) is identical to
  `analysis/p0e12/expected.out`, both serial and with parallelism forced.
- `TestPort_ComputedKeyOverBorrowedScan` runs on a PG 18.3 arm and a goopg arm.
  - It covers: GROUP BY over substr, upper(substr) and split_part; max(substr);
    merge and hash joins on substr; ORDER BY left(...).
  - Each runs serial, serial with hash nodes disabled, and parallel, and the
    goopg results must equal PG's.
  - On HEAD's sources it fails: merge join 147 429 992 rows, upper(substr) 4 038
    keys, split_part 43 keys.
- Regress against a HEAD binary, 22 cases: no change; `join` times out on
  both.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep, TPC-H acceptance arm
  (24 MATCH, values identical to arm-p0e11).

## Left open

A computed value still does not carry its source's arena mark. Any new node
that keeps rows from a borrowed scan without going through a Project or
`aggregateOp.retain` must copy computed values itself (`ownComputedValue`).
Recorded in the deferral ledger.
