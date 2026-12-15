# Deferred constraint triggers fire at COMMIT (P0-E14)

Status: done 2026-12-15.

## Problem

P0-E14 listed two symptoms.

1. `BEGIN; SET ROLE r; ROLLBACK;` left `current_user` = r. This no longer
   reproduces at 852c50c1e (`analysis/p0e14/repro-role.sql` matches PG 18.3);
   earlier transaction-state work restores the role on abort.
2. A `CONSTRAINT TRIGGER … DEFERRABLE INITIALLY DEFERRED` fired at the INSERT,
   so a deferred trigger that raises failed the INSERT instead of the COMMIT.

PG's `AfterTriggerSaveEvent` (src/backend/commands/trigger.c) puts a deferred
constraint trigger's row event in the transaction's after-trigger list, after
its WHEN condition passes:

- `AfterTriggerFireDeferred` fires the list at COMMIT;
- `SET CONSTRAINTS … IMMEDIATE` fires the events it makes immediate;
- an abort discards them.

goopg ran every row trigger at the row.

## Changes

- `internal/executor/deferred_trigger.go` (new):
  - `triggerDeferredToCommit`: an AFTER ROW constraint trigger that is
    DEFERRABLE and deferred (INITIALLY DEFERRED, or a SET CONSTRAINTS override,
    read through the same `constraintDeferredByName` the deferred FK/UNIQUE
    checks use) inside a transaction block is queued.
  - `DeferredTriggerEvent` holds owned copies of OLD/NEW.
  - `RunDeferredTriggerEvents` fires the queue in order, including events
    queued by a deferred trigger's own body.
  - `TakeDeferredTriggerEventsMatching` serves SET CONSTRAINTS IMMEDIATE.
- `fireTriggersCols` (operators_trigger.go) queues such an event instead of
  running the body.
- Both COMMIT paths run the queue first, before the deferred FK/UNIQUE/EXCLUDE
  checks, and roll back on an error:
  - `transactionOp.execCommit`;
  - the simple-query COMMIT in internal/postmaster/txn_verb.go.
- `setConstraintsOp` fires the matching events on IMMEDIATE.
- The session's end-of-transaction reset discards the queue, as it does the
  other deferred queues.

## Verification

- `analysis/p0e14/repro-deferred.sql` is identical to PG 18.3.
- `TestPort_DeferredConstraintTriggerFiresAtCommit` runs on both arms and
  compares notices and results with the PG 18.3 arm. It covers:
  - firing at COMMIT (a log table is empty before COMMIT and filled after);
  - ROLLBACK discards the queue;
  - a raising deferred trigger fails the COMMIT;
  - SET CONSTRAINTS name IMMEDIATE;
  - SET CONSTRAINTS ALL DEFERRED on an INITIALLY IMMEDIATE trigger;
  - DELETE.

  It fails on HEAD's sources.
- Regress against a HEAD binary, two runs each:
  - triggers 783→781 (stable across runs);
  - foreign_key and constraints unchanged;
  - plpgsql stayed within its known flapping range (no constraint triggers in
    that script).
- 46 existing trigger/deferral/constraint port tests pass, as does
  `go test ./internal/postmaster/`.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep, TPC-H acceptance arm.

## Left open

- In autocommit, PG fires a deferred trigger at the implicit COMMIT, after the
  statement's command tag and after all its rows. goopg still fires it per row
  at the statement. More generally, PG fires every AFTER ROW trigger at the end
  of the statement (the after-trigger queue); goopg fires them per row.
  Filed as M0150-0055.
- A savepoint rollback does not drop events queued after the savepoint
  (AfterTriggerEndSubXact). The deferred FK/UNIQUE queues share this gap.
  Recorded in the deferral ledger.
- Found while probing, filed:
  - M0150-0056: reading `old.<col>` in an INSERT trigger errors; PG gives NULL.
  - M0150-0057: a trigger's RAISE error lacks PG's `CONTEXT:` line.
