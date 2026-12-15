# RETURNING ctid reports the written tuple's TID (M0149-0001h1a84)

Status: done 2026-12-16.

## Problem

`insert into t values (1) returning ctid` returned NULL; PG 18.3 returns
`(0,1)`. The same held for UPDATE and DELETE, for PL/pgSQL
`RETURNING ctid INTO`, and for a data-modifying CTE. brin.sql's loop
`INSERT … RETURNING ctid INTO curtid; EXIT WHEN curtid > tid '(2, 0)'` never
ended.

## Cause

PG projects RETURNING from the slot the table AM just filled, and its
`tts_tid` is the new tuple (INSERT, UPDATE) or the deleted one (DELETE).
goopg evaluated RETURNING with `evalExpr` over a bare row, and `CTIDExpr`
reads the TID only from a slot that carries one, so the result was NULL.

## Change

`internal/executor/operators_storage.go`:

- `returningSlot` builds the evaluation slot: a MaterializedSlot carrying the
  TID when it is known, or the plain row view.
- insertOp, updateOp and deleteOp hold a pending `retTID`. Each write site
  sets it, and the op's RETURNING helper consumes and clears it.
  - **INSERT:** `writeHeapRowReturning`'s pointer, partitioned or not.
  - **UPDATE, non-HOT:** the new pointer on the index-scan, seq-scan and
    UPDATE … FROM paths, including cross-partition moves.
  - **UPDATE, HOT:** the new line pointer on the same block, which
    `tryApplyHOTUpdateOut` now reports. `tryApplyHOTUpdate` keeps its
    signature as a wrapper.
  - **DELETE:** the victim's block and slot.

`internal/executor/operators_upsert.go`: the same field for both write
branches of INSERT … ON CONFLICT.

## Verification

- `TestPort_ReturningCtid` (PG 18.3 arm) covers:
  - single-row and multi-row INSERT, `t.ctid, *`, and INSERT … SELECT;
  - UPDATE, non-HOT UPDATE and DELETE;
  - a PL/pgSQL `RETURNING ctid INTO`;
  - a data-modifying CTE;
  - partitioned INSERT, cross-partition UPDATE and DELETE;
  - ON CONFLICT DO UPDATE, twice.

  15 of its checks fail on HEAD.
- Regress against a HEAD binary, 10 cases:
  - brin now finishes (it timed out at 600 s before) with 56/560, the
    inventory's figure;
  - returning, insert_conflict, update, insert, with, merge, triggers and
    generated_stored are unchanged.
- Gates:
  - units;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm.

  Out of the fire set's scope.

## Left open

- `RETURNING xmin` (and xmax, cmin, cmax) does not resolve anywhere; that is
  M0146-0239.
- MERGE … RETURNING ctid is still NULL (M0150-0076): mergeOp's update write
  goes through a helper that does not see the op.
- RETURNING over an updated catalog virtual table (pg_database,
  pg_amproc) has no heap TID, so its ctid stays NULL.
