# Tuple routing evaluates partition key expressions fully (P0-E31)

Status: done 2026-12-16.

## Problem

An INSERT into a table partitioned by an expression key failed with
`no partition of relation … found for row`, or landed in the DEFAULT
partition. Examples: `PARTITION BY LIST (upper(c))` and regress
partition\_join's `LIST (ltrim(c, 'A'))`.

`routeToPartitionDepth` computed key expressions with
`evalPartitionKeyExpr`, a small hand-written evaluator:
- it knew column references, a few integer operators, constants and
  `abs()`;
- any other function gave NULL, so the key matched no partition, or matched
  the NULL partition (regress insert's `part_null`);
- `%`, `>` and the other operators were rejected outright.

## What PG does

`FormPartitionKeyDatum` (executor/execPartition.c) prepares the partitioned
table's `partexprs` once with `ExecPrepareExprList` and evaluates them over
the row with the ordinary expression evaluator, so any immutable expression
works.

## Design

`partitionKeyExprValue` (internal/executor/operators\_storage.go) handles the
expression keys:
- It resolves the key against the partitioned table's columns the way an
  expression index key is resolved (`optimizer.ResolveIndexPredicate`).
- It evaluates the result with `evalExpr`.
- The resolved expression is cached per statement in `Context.partKeyExprs`,
  keyed by the catalog's parser expression, so a multi-row INSERT or COPY
  resolves each key once.
- A key the resolver cannot bind falls back to `evalPartitionKeyExpr`.

Routing is the only place that evaluates key expressions. INSERT, COPY, the
partition-moving UPDATE, INSERT … ON CONFLICT and `satisfies_hash_partition`
all route through `routeToPartitionDepth`, so they all gain the fix. The DDL
sites only deparse the key.

## Verification

- `TestPort_PartitionExpressionKeyRouting` (PG 18.3 arm; fails on HEAD)
  covers:
  - LIST on `upper()`, `ltrim()`, `%` and a boolean comparison;
  - multi-column RANGE expressions;
  - a nested level;
  - a partition-moving UPDATE;
  - COPY;
  - a row that matches no partition.
- Regress, against a HEAD build:
  - insert 240 → 226 (HEAD 238 in this order): rows formerly misrouted to
    `part_null` now land where PG puts them;
  - partition\_join 1775 → 1762 (`plt1_e` is no longer empty);
  - partition\_prune, partition\_aggregate, hash\_part, create\_table and
    partition\_info are unchanged.

## Not done (filed)

- M0150-0081 (S2): hash partitioning seeds `hash_bytes_extended` and
  `hash_bytes_uint32_extended` wrongly:
  - the seed's high word goes to `c` where PG uses `a`;
  - the byte hash skips the seeding `mix`.
  So every hash partition key routes differently from PG.
- M0150-0082: "no partition … found for row" lacks PG's "Partition key of the
  failing row contains …" DETAIL.
- M0150-0083: the planner does not prune partitions on an expression key.
  This is a plan gap only; the results are correct.
- A direct INSERT into a partition does not check an expression key's
  partition constraint. This was ledgered already as M0134-0005ag
  (`buildPartitionConstraintDef` returns "").
