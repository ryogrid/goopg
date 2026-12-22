# 04 — Transaction callbacks and the connection cache

- Status: accepted
- Date: 2026-12-22

Oracle: `CONTRIB/connection.c`, `postgres/src/backend/access/transam/xact.c`.
Current state and the complete site list: [appendix a4](appendix/a4-current-connection-xact.md) §2.

## 1. `XactCallbacks`

One object per client session, owned by `connTxState`
(`internal/postmaster/conn_tx.go`) and reachable from `executor.Context` by
pointer. It is not placed on `BasicSession`, which `PREPARE TRANSACTION` moves
away and which autocommit recreates per message.

```go
type XactCallbacks struct { /* registered handlers, per-xact state */ }
func (x *XactCallbacks) Register(xact func(context.Context, XactEvent) error, sub func(context.Context, SubXactEvent, int) error)
func (x *XactCallbacks) PreCommit(ctx *Context) error
func (x *XactCallbacks) PrePrepare(ctx *Context) error
func (x *XactCallbacks) Commit()
func (x *XactCallbacks) Prepare()
func (x *XactCallbacks) Abort()              // Commit, Prepare, Abort: the first one counts
func (x *XactCallbacks) PreCommitSub(ctx *Context, level int) error
func (x *XactCallbacks) AbortCurrent(level int)  // an error at level: aborts that level only, once
func (x *XactCallbacks) AbortSubs(from, to int)  // levels leaving the stack, skipping one already aborted
func (x *XactCallbacks) Begin()              // re-arms the guards
x.Warning(code, msg, detail, hint, context)  // WARNING sent at once; abort has no statement to queue it on
```

The code is `internal/executor/xact_callbacks.go`; the postmaster raises the top-level events in `internal/postmaster/xact.go` and
`txn_verb.go`.

The context a callback gets is that of the committing statement, so a remote COMMIT can be cancelled; for an abort it never ends.

With nothing registered every call is a nil check, so sessions that never use
a foreign table pay nothing measurable.

### Ordering rules (from `xact.c`)

- PRE_COMMIT runs after deferred triggers and before ON COMMIT actions and the
  commit record. An error turns the commit into an abort, and ABORT then fires.
- Abort callbacks run at the time of the error, not when the client sends ROLLBACK, but only for the
  *current* level. At nest level 1 an error fires ABORT. At level N > 1 it fires only ABORT_SUB(N); outer levels and the
  remote transaction stay open, so that `ROLLBACK TO` an outer savepoint works. A later ROLLBACK fires ABORT_SUB for each remaining
  live level, innermost first, then ABORT. `ROLLBACK TO` fires ABORT_SUB down to and including the named level.
- COMMIT of a block with open savepoints fires PRE_COMMIT_SUB for each level,
  innermost first, then PRE_COMMIT.
- `COMMIT PREPARED` / `ROLLBACK PREPARED` fire nothing for the prepared transaction, only the events of the command's own.

- **Open portals are dealt with before PRE_COMMIT** (`PreCommit_Portals`, `xact.c:2257-2280`): holdable cursors are
  materialised, others closed, repeating together with deferred triggers while either queues more work. On abort they are dropped without being read. Today
  `connTxState.End()` calls `drainCursorPortals()` after commit *and* after rollback and runs each cursor
  to completion under `context.Background()`; with a foreign cursor that would FETCH after the remote COMMIT.
- On the extended protocol planning happens before `TxnMgr.Begin`; Begin and the callback context
  move ahead of planning, because planning may open a remote transaction (05 §1).

### Sites

All rows of a4 §2.3, §2.4 and §2.6 are converted. Existing defects in the way are fixed as separate commits:

1. **CommandComplete before commit.** The simple protocol writes the last
   statement's tag before the autocommit commit. It must be held back until
   PRE_COMMIT and the commit have succeeded (`finish_xact_command` precedes
   `EndCommand` in `exec_simple_query`).
2. **PL/pgSQL `EXCEPTION` blocks start no subtransaction**, so work done
   before a caught error survives. They get a real one. The SAVEPOINT code cannot be called as is: it
   requires an explicit block and assigns XIDs eagerly. Requirements: internal unnamed levels, sub-XIDs assigned
   on first write only (read-only functions burn none and work on a standby), GUC values restored on
   abort of a level (`SET` survives `ROLLBACK TO` today), `COMMIT` inside such a block raises 2D000.
3. **`RETURN` inside a nested PL/pgSQL block yields NULL** (`plpgsql_runtime.go`, nested-block arm discards the value). Fixed before 2,
   since both change the same arm.

**Mechanism for ordering on the wire.** `writeQueryError` writes ErrorResponse and ReadyForQuery together from about 95 call sites, and tags are
written at many more. Rather than editing them, the per-connection frame writer gets (a) a *pending CommandComplete* slot that the commit
step flushes or drops, and (b) a hook that runs right after each ErrorResponse, in which abort cleanup and its warnings happen. That is
where `PostgresMain` aborts (`EmitErrorReport`, then `AbortCurrentTransaction`), so warnings arrive between ErrorResponse and ReadyForQuery on the
simple protocol, and before the skip to Sync on the extended one, which writes no ReadyForQuery with the error. Transactions the server opens
itself (simple message, Execute, COPY) share one type, `ownXact` (`internal/postmaster/xact.go`), whose abort that hook runs. Three COPY paths that ignore commit errors must report them.

`Context.AddWarningFields(code, msg, detail, hint, where)` sends a warning with CONTEXT, and the extended protocol sends
notices when they are raised, because `pgfdw_report_error(WARNING)` uses both. Outside a statement (abort callbacks)
the same is `XactCallbacks.Warning`.

**What still runs outside a transaction.** goopg plans a statement at Parse, to report its errors there, and at Describe,
to learn its columns; PostgreSQL only analyses it at those points. No transaction is open then, so planning must not contact a
remote server from there: it uses local estimates, and the plan of the Execute, inside the transaction, is the one that counts.
A plan cached at Describe is reused by Execute, so a plan that needs a remote estimate must not be cached (`planCacheIsCacheable`).

## 2. Connection cache

Port of `connection.c` with one `connCache` per session (`internal/contrib/postgresfdw/connection.go`). It is a `SessionModuleState` in the session's
`executor.SessionModules`, which `connTxState` owns and `Context` points to, since the postmaster cannot name a contrib type (a session is one
goroutine at a time; the pointer is nil in parallel workers, where asking for a connection is an error). `SessionModules` also has what
connection.c takes from `MyProcPort`. Entry fields are those of `ConnCacheEntry`:
key user-mapping OID, `conn`, `xactDepth`, `havePrepStmt`, `haveError`,
`changingXactState`, `parallelCommit`, `parallelAbort`, `invalidated`, `keepConnections`, `serverOID`, `pendingAreq`.

| Behaviour | Port of |
|---|---|
| look up, connect, retry once if the error is 08006, the connection status is bad and `xactDepth` was 0 | `GetConnection` :203 |
| option merge, `application_name` escapes, fallback name, client encoding | `connect_pg_server` :479, `process_pgfdw_appname` |
| password checks before and after connecting (2F003) | `check_conn_params` :715, `pgfdw_security_check` :432 |
| remote session settings | `configure_remote_session` :767 |
| `START TRANSACTION ISOLATION LEVEL REPEATABLE READ` or `SERIALIZABLE`, then `SAVEPOINT s2..sN` | `begin_remote_xact` :848 |
| commit / abort / parallel commit / parallel abort | :1033 – :2160 |
| 30 s cleanup limit, cancel with re-cancel, connection dropped when cleanup fails | :1415 – :1731 |
| error mapping with `remote SQL command: ...` context | `pgfdw_report_error` :977 |
| SCRAM pass-through | `UseScramPassthrough`, `pgfdw_has_required_scram_options` |

Cleanup uses its own context with the 30 s limit: the statement's context is already cancelled at that point.
Waiting for a remote result selects on the statement context, so `pg_cancel_backend`, client cancel, `statement_timeout`
and backend termination interrupt it, with the error made by `statementCanceled`.
`statement_timeout` and `lock_timeout` now apply on the extended protocol and to COPY as well, since a hung remote would otherwise block forever. They
do not apply to the commit after the statement (`statementContext` in `internal/postmaster/xact.go`).

The password rule protects against a non-superuser borrowing the server's own
credentials (`.pgpass`, trust from localhost). It is security-relevant and gets
tests for each branch: superuser, `password_required=false`, missing password, password given but unused by the server, SCRAM pass-through.

### Invalidation

goopg has no syscache messages, but all sessions share one in-process catalog.
Each entry stores the state of its server and mapping rows (`catalog.ForeignRowState`: version, existence, options). It is compared
in `GetConnection`, at each client message, in the SQL functions and at transaction end, but only if `ForeignRowEpoch` has changed.
The version is counted where the catalog row is written (`ForeignRowChanged`), so it also covers GRANT, and not the rename of the wrapper, as
upstream. Rollback does not restore it: upstream drops the connection even when the ALTER is rolled back, and `invalidated` is sticky.
A rollback changes the epoch too, since the options go back to the old ones for the other sessions.
Changed: disconnect at once if `xactDepth == 0`, otherwise set `invalidated` and close at transaction end.

### Whose mapping

Scans and DML use the relation's `checkAsUser` (view owner), else the current user (:1537, :4028); TRUNCATE and IMPORT the current user; ANALYZE the
**table owner** (:4978).

### Session end

`SessionModules.Close` is deferred so that it runs after the open transaction has been rolled back.

## 3. Options and validator (`option.c`)

Port of `postgres_fdw_validator` and `InitPgFdwOptions`:

- libpq options come from the client's table; hidden are `D`-class options (including `replication` and the `scram_*_key` pair),
  `fallback_application_name`, `client_encoding` and `oauth_*`. `user` and secret (`*`) options belong to mappings, the rest to servers.
- `sslcert`, `sslkey`, `gssdelegation`, `use_scram_passthrough` are valid on server and mapping.
- Superuser only (42501 + HINT): `password_required=false`; `sslcert`/`sslkey` on a mapping.
- Unknown option: HV00D with HINT `Perhaps you meant the option "...".` (`ClosestMatch`, distance 4) or `There are no valid options in this context.`
- Booleans 42601; numeric options 22023; unknown name in `extensions` is WARNING 42704.
- `use_scram_passthrough` is not validated at DDL time; at run time the server's setting is looked up before the mapping's (:683).

## 3a. SQL functions

`postgres_fdw_get_connections` (both versions, with the "closed" probe),
`postgres_fdw_disconnect`, `postgres_fdw_disconnect_all`: ports of
`connection.c:2165-2460`, including the WARNING when a connection is in use.

## 4. SCRAM keys and wait events

The login's ClientKey and ServerKey are returned by `Exchange` as `*auth.SCRAMKeys`, which keeps them in a closure so that no log call or dump can
print them, and stored in the session's `SessionModules`. With `use_scram_passthrough` both are sent as base64
and `require_auth=scram-sha-256` is forced. As upstream this only works if both servers hold the
same verifier; a goopg role stored in plaintext cannot use it.

Wait events `PostgresFdwConnect`, `PostgresFdwCleanupResult`, `PostgresFdwGetResult` appear under type `Extension`.

## 5. Tests

A remote PostgreSQL with `log_statement=all` gives the exact statement sequence;
the same local script on the oracle must produce the same sequence for commit, rollback, savepoint
release/rollback at several depths, errors at PRE_COMMIT (remote deferred constraint), caught plpgsql errors,
cancel during fetch, terminated remote backend, PREPARE TRANSACTION and session exit. `TestPostgresFdwSequences` does that; its expected file is
written by the same test running against the original (`GOOPG_PGFDW_ORACLE=$(scripts/pgfdw-oracle.sh bindir)`). It also covers the password rules and the validator.
