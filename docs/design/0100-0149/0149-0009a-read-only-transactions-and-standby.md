# 0149-0009a — Read-only transactions, and a hot standby that is read-only

Status: done (2026-12-10). This is a correctness fix (S2, divergent data on a standby). It also closes the older task
"Read-only transactions are not enforced; `default_transaction_read_only` is ignored".

## The defect

On a goopg streaming standby with `pg_is_in_recovery()` = `t`, several writes succeeded:

- `CREATE TABLE`, `INSERT` and `txid_current()` all succeeded, and the standby silently diverged from its primary.
- Only plain-protocol `INSERT` / `UPDATE` / `DELETE` / `MERGE` were refused (M0149-0077b). Even those went through on
  the extended protocol, whose executor context never learned it was on a standby.

On a primary, read-only mode was not enforced either:

- `BEGIN READ ONLY`, `SET TRANSACTION READ ONLY` and `default_transaction_read_only` did not stop writes.
- `SHOW transaction_read_only` answered 42704.

## PG 18.3's mechanism and the goopg port

| PG 18.3 | goopg |
|---|---|
| `StartTransaction`: `XactReadOnly = DefaultXactReadOnly \|\| RecoveryInProgress()` | `executor.XactReadOnly(ctx)` is true on a standby. Inside a block it is the block's mode (`Session.IsReadOnlyTxn`); in an implicit transaction it is `default_transaction_read_only` |
| `BEGIN` / `START TRANSACTION` with `READ ONLY` / `READ WRITE`, last item wins | The grammar keeps `READ WRITE` (`txModes.rwSet`) and sets `BeginStmt.ReadWrite` and `SetTransactionStmt.ReadOnly/ReadWrite`. `beginReadOnlyMode` runs in both BEGIN paths (executor `execBegin` and postmaster `applyTransactionVerb`) |
| `check_transaction_read_only` | `checkSetTransactionReadWrite`: 25001 inside a subtransaction, 0A000 "cannot set transaction read-write mode during recovery". It applies to `SET TRANSACTION READ WRITE`, `SET transaction_read_only = off` and `BEGIN READ WRITE` (which fails, so no block is entered) |
| `ExecCheckXactReadOnly`: non-temp targets of DML and row marks | `checkXactReadOnlyTarget` in the insert / upsert / update / delete / merge operators and in `lockRowsOp` ("SELECT FOR UPDATE" etc., `CreateCommandName`). Temp tables are exempt except on a standby, which has none |
| `standard_ProcessUtility` + `ClassifyUtilityCommandAsReadOnly`, then `PreventCommandIfReadOnly` and `PreventCommandDuringRecovery` | `classifyUtilityReadOnly` / `checkUtilityReadOnly`, checked in `ddlOp.Next` and in the VACUUM / ANALYZE / CLUSTER / REINDEX operators. Command tags moved from postmaster to `executor/command_tag.go` so the executor can name the statement |
| Server-layer statements | Role DDL (`tryHandleRoleDDL`), database DDL (`tryHandleDatabaseDDLWith`), LISTEN / NOTIFY and PREPARE TRANSACTION / COMMIT / ROLLBACK PREPARED are refused on a standby with PG's texts |
| `DoCopy`: COPY FROM | `checkCopyFromReadOnly`. On a standby: "cannot execute COPY during recovery" (the utility gate's tag). Into a non-temp table in a read-only transaction: "cannot execute COPY FROM in a read-only transaction" |
| `pg_current_xact_id`: `PreventCommandDuringRecovery("pg_current_xact_id()")`; `GetNewTransactionId`: "cannot assign TransactionIds during recovery" | The `txid_current` / `pg_current_xact_id` arm, and `Context.MaterializeWriterXID` as the backstop for every write path |
| `nextval` / `setval` / large-object writers: `PreventCommandIfReadOnly` | These now use `XactReadOnly` instead of the explicit `BEGIN READ ONLY` flag |
| `transaction_read_only` GUC | SET / SHOW are handled in the executor, which knows the live value. The simple-query path routes them there (`isTransactionReadOnlyGUCStmt`) |
| SET TRANSACTION completes as `SET` | `UtilityCommandTag` returns `SET` (it returned `OK`) |

The extended-protocol and COPY contexts now set `Context.IsStandby`, as the simple path did. This also corrects
`pg_is_in_recovery()` over the extended protocol.

The texts and SQLSTATEs were captured from a PG 18.3 primary and its streaming standby (scratch clusters on 5534/5535).

## Residuals (deferral ledger 2026-12-10, M0149-0009a)

- "Transaction read-write mode must be set before any query" (25001, `FirstSnapshotSet`) is not checked. goopg does
  not track whether a read-committed transaction has taken its first snapshot.
- `RESET transaction_read_only` and `SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY` are not specialised.
- A batched `SET transaction_read_only = on; INSERT …` in one implicit transaction does not make the INSERT read-only.
- Over the extended protocol, LISTEN / NOTIFY reach `notifyStmtTag` without the recovery check.
- Database and role DDL on a primary ignore `default_transaction_read_only`; only the standby case is checked.
- `transaction_isolation`, `transaction_deferrable` and `default_transaction_deferrable` are still not live.

## Tests

- `internal/postmaster` `TestReadOnlyTransactionsAndStandby` runs a server whose `IsStandby` flips:
  - **Standby:** it refuses every command class above with PG's codes and texts, and `transaction_read_only` is on.
  - **After promotion:** the same writes succeed.
  - **Primary read-only modes:** `BEGIN READ ONLY`, `SET TRANSACTION READ ONLY` and `default_transaction_read_only`
    are checked, including the temp-table exemption, the subtransaction rule, `BEGIN READ WRITE` overriding the
    default, and the `SET` tag.
- `internal/executor` `TestXactReadOnlyChecks` checks the helpers and the classifier.
- `internal/testport` `TestE2E_NativeOnlyReplicationAndPromotion`, on a real goopg standby, asserts before promotion
  that the standby is in recovery and refuses INSERT, CREATE TABLE and `txid_current()`.
- Regress `transactions` 257 → 208 mismatched lines; `guc`, `sequence`, `copy2` and `prepared_xacts` are unchanged,
  and `largeobject` still passes. Recovery ports 001, 004, 006, 010, 012, 015, 016, 021 and 030 pass.
