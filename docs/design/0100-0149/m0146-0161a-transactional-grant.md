# M0146-0161a — GRANT and REVOKE follow the transaction

Status: done (2026-12-13). This is a correctness fix (S2, privilege), not plan-parity work.

## The defect

A GRANT in a transaction block, or in a query with more than one statement, reported success and recorded nothing. Only
the autocommit path had an implementation: a text scanner in the postmaster that ran before the executor. The same
scanner ignored `ON ALL ... IN SCHEMA` and `GRANT OPTION FOR`, accepted names and roles that do not exist, and let any
role grant anything.

## What goopg does now

- **Parser.** The compat scanner builds an `ObjectACLChange` for tables, sequences, schemas, functions, procedures,
  routines, foreign servers and foreign-data wrappers, named or `ALL ... IN SCHEMA`. A routine list is handed to the
  `DROP FUNCTION` grammar, which has the same `function_with_argtypes_list`. A mixed list such as
  `GRANT SELECT (a), INSERT ON t` sets `AttrACL` as well. No `.y` change was needed.
- **Executor.** `execObjectACLChange` (`internal/executor/object_acl.go`) follows `ExecuteGrantStmt`: objects, then
  grantees, then privileges, then one ACL at a time. It is the only path; the postmaster scanner is gone.
- **ACL arithmetic.** `acl_merge.go` is a port of `aclupdate`, `recursive_revoke`, `check_circularity`, `aclmask`,
  `select_best_grantor` and `restrict_and_check_grant`, shared with large objects.
- **Two grantors for one grantee.** The store had one entry per grantee, so a revoke by one grantor could not leave the
  other's grant. `InMemory.aclItems` now keeps the exact item list next to the maps the permission checks read. The
  ACL columns are rendered from it, so an ACL that is back at the owner's default also shows as PG shows it.
- **Rollback.** The store is not transactional, so each change records an undo that `ROLLBACK`, `ROLLBACK TO` and a
  failed implicit transaction run. Types, columns, databases and parameters record one too.
- **Concurrent GRANT.** `claimACLChange` waits for a running transaction that changed the same ACL. If that one commits,
  the statement fails with PG's `tuple concurrently updated`.

## Three older defects it uncovered

- **A lost connection undid nothing in memory (S1, data loss).** `rollbackOpenTxnOnTeardown` aborted the transaction but
  skipped `ProcessRollbackUndos`. `BEGIN; TRUNCATE t;` and then a dropped connection left `t` empty, where PG keeps the
  rows. A created table stayed registered and a GRANT stayed in force. The teardown now runs the same undos as
  `ROLLBACK`.
- **A rolled-back catalog change left duplicate rows.** The old row version keeps the aborted transaction as its xmax.
  The rewriters skipped every row with an xmax, so the next change added a version and left the old one live. They now
  ask whether that transaction aborted (`catalogTupleDeleted`). The cached row positions of functions and schemas are
  restored by an undo.
- **CREATE SCHEMA did not record its owner.** Every schema belonged to `postgres`, also with `AUTHORIZATION`.

## Not covered

- A change is visible to other sessions before it commits, as for goopg's other in-memory catalog changes.
- Column, database and parameter GRANTs do not check the caller's rights: any role can grant itself one (M0150-0009).
- GRANT on a language, a tablespace, a built-in function, an aggregate or an unknown type reports success and does
  nothing (M0150-0012).
- `regress/event_trigger` went from 233 to 235 mismatched lines. goopg drops a role that owns an event trigger, where PG
  refuses, and `CREATE SCHEMA ... AUTHORIZATION` now reports the missing role.

## Verification

`TestPort_GrantIsTransactional` has 20 sequences and 24 errors or warnings with PG 18.3's texts. `TestParseGrantObjectACL`
and `TestRestoreObjectACL` cover the parser and the store. In a side by side run of the same script, the remaining
differences are the ones listed here. Regress `privileges` went from 542 to 525 and `sequence` from 39 to 35.
