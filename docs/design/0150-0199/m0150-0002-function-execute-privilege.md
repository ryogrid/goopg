# M0150-0002 — EXECUTE is checked when a routine is called

Status: done (2026-12-13). This is a correctness fix (S2, privilege), not plan-parity work.

## The defect

`REVOKE EXECUTE ON FUNCTION f() FROM PUBLIC` was stored, and `has_function_privilege` answered correctly, but no call ever
looked at it. Any role could run any user function or procedure, including a SECURITY DEFINER one.

## What goopg does now

`checkRoutineExecute` (`internal/executor/has_privilege_objects.go`) is PG's
`object_aclcheck(ProcedureRelationId, ..., ACL_EXECUTE)`. It costs nothing for a superuser and one lookup while the ACL
is NULL. It runs in the places PG runs it:

| PG | goopg |
| --- | --- |
| `ExecInitFunc` | `evalStoredRoutineFuncCall` |
| `init_sexpr` (set-returning) | `userSrfScanOp.Open`, `projectSetOp.Open` |
| `ExecuteCallStmt` | `callOp.Open` |
| `CreateTriggerFiringOn` | `execCreateTrigger` |
| `DefineOperator` | CREATE OPERATOR in `execCompatNoop` |
| `lookup_agg_function` | `execCreateAggregate` |

The check is not in `executeStoredRoutine`, because PG checks nothing when it calls a function for itself: firing a
trigger, or a hash or btree support function. The role is the current user, so the body of a SECURITY DEFINER function
is checked against its owner, and a function in a view against the caller.

A strict call with a constant NULL argument is not checked, because PG's planner folds it away.

## Not covered

- PG checks at executor start; goopg checks a scalar call when it is evaluated. A call that is never reached (no input
  rows, an untaken CASE branch, plain EXPLAIN) is refused by PG and accepted here. Overloads are resolved from the
  argument values, so the routine is not known earlier.
- An aggregate has no stored ACL (M0150-0012), and its component functions are checked when it is created but not again
  for its owner at each use.
- Built-in functions that initdb revokes from PUBLIC can be called by any role (M0150-0013).

## Verification

`TestPort_FunctionExecutePrivilege` runs 25 statements as four roles, before and after a restart, and a cached plan
across GRANT and REVOKE. The same script against PG 18.3 differs only as listed above. Regress: `create_procedure`
28 to 27, `create_operator` 38 to 37, `privileges` 525 to 523; 26 other cases that use functions or roles are unchanged.
