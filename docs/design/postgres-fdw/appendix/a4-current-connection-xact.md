# postgres_fdw port: outbound connection, transaction callbacks, errors, invalidation

Read-only research on branch `after-planparity-261029` (HEAD 63f27f2eb). Paths are relative to
`<repo>` unless absolute. "Verified live" = run against a throwaway goopg built
from this tree (port 5534, now stopped and deleted); the script is
`(session scratch, not kept) research-connection-xact-probe.sql`.
Everything else is from reading code. "NEW" marks something that does not exist.

## 0. Conclusions

1. No usable outbound client exists. Write a new small libpq-like package. lib/pq is not linked into
   the server and cannot do what connection.c needs after a cancel.
2. No xact/subxact callback registry exists. Commit and abort are open-coded at about 25 sites; the
   list is in section 2.
3. PL/pgSQL EXCEPTION blocks start no subtransaction. Verified live: a row inserted in the try body
   survives the caught error (PG: rolled back). postgres_fdw's subxact logic cannot be right until fixed.
4. On the simple protocol the last statement's CommandComplete is written before the autocommit
   commit, so a failing PRE_COMMIT would send CommandComplete and then ErrorResponse.
5. ALTER SERVER is a silent no-op, ALTER USER MAPPING fails, IMPORT FOREIGN SCHEMA does not parse.
   The invalidation tests in postgres_fdw.sql are blocked on that DDL, not only on a message bus.
6. No invalidation bus. All sessions share one in-process catalog, so comparing a fingerprint is enough.
7. SCRAM keys of the client login are computed and thrown away. There is no TLS in either direction.
8. statement_timeout is not applied on the extended protocol (verified live).

## 1. What connection.c needs, and what goopg has

### 1.1 connection.c requirements (postgres/contrib/postgres_fdw/connection.c)

| Area | Lines | Needs |
|---|---|---|
| ConnCacheEntry | :54-73 | key = user mapping OID; conn, xact_depth, have_prep_stmt, have_error, changing_xact_state, parallel_commit/abort, invalidated, keep_connections, serverid, two hash values, pendingAreq |
| GetConnection | :203 | registers xact + subxact + 2 syscache callbacks on first use; one reconnect when the error is 08006, the conn is BAD and xact_depth was 0 |
| check_conn_params | :432 | 2F003 "password or GSSAPI delegated credentials required" unless superuser / password_required=false; after connect needs PQconnectionUsedPassword / UsedGSSAPI |
| connect_pg_server | :479 | server options, then mapping options (last wins); application_name GUC with escapes; fallback_application_name; client_encoding = database encoding; scram_client_key/scram_server_key base64 + require_auth=scram-sha-256; failure = 08001 with DETAIL PQerrorMessage |
| configure_remote_session | :767 | PQserverVersion; SET search_path / timezone / datestyle / intervalstyle / extra_float_digits |
| begin_remote_xact | :848 | local isolation (SERIALIZABLE, else REPEATABLE READ); loops SAVEPOINT s%d up to the nest level |
| pgfdw_report_error | :977 | SQLSTATE (default 08006), primary, detail, hint, context + errcontext "remote SQL command: %s"; level ERROR or WARNING |
| xact callback | :1033 | PRE_COMMIT, PRE_PREPARE (0A000), COMMIT/PREPARE (sanity error), ABORT |
| subxact callback | :1183 | PRE_COMMIT_SUB, ABORT_SUB; reads the nest level while the subxact is still current |
| cancel / cleanup | :1415-1731ff | 30 s limit, cancel request, re-cancel after 1 s doubling, connection still usable after |
| parallel commit/abort | *_begin / finish_* | send without waiting on several conns, then collect |
| SRFs | end of file | PQbackendPID; closed-by-peer check with poll(POLLRDHUP) on PQsocket |

API surface to provide: start/poll connect, Status, ErrorMessage, ServerVersion, UsedPassword,
UsedGSSAPI, SendQuery, SendQueryParams, SendPrepare, SendQueryPrepared, GetResult (several results),
IsBusy/ConsumeInput or an equivalent wait, TransactionStatus (IDLE/ACTIVE/INTRANS/INERROR),
BackendPID, peer-closed check, Cancel (separate connection, same encryption), Finish, notice hook,
per-field error access, and ConnDefaults (option.c builds its valid-option list from PQconndefaults,
skipping dispchar "D" and handling "*").

### 1.2 Existing code

| Code | What it does | What it lacks |
|---|---|---|
| internal/libpq/frame.go | FrameReader :42/:52, ReadFrame :105 (payload aliases a reused buffer), FrameWriter :223, WriteFrame :231 | limit 16 MiB (protocol.go:42): a larger remote DataRow is drained and returns ErrFrameTooLarge; use NewFrameReaderWithLimit with a much larger cap. WriteFrame has the same cap at :240 |
| internal/libpq/messages.go | client-side writers: WriteStartupMessage :16 (random map order, protocol 3.0), WriteQuery :37 | no Parse/Bind/Describe/Execute/Sync/Password/CancelRequest/SSLRequest writers, no ErrorResponse decoder |
| internal/libpq/auth | server side: exchange.go Exchange :35, runCleartext :66, runMD5 :103, runSCRAM :151 | no client side; no channel binding. Reusable, unexported: pbkdf2HMACSHA256 scram.go:453, hmacSHA256 :493, sha256Sum :499, xor :504, pgSASLPrep saslprep.go:61, MD5Shadow userstore.go:154 |
| internal/replication/walreceiver.go | DialWalReceiver :213, handshake :310, parsePrimaryConninfoFull :1247 | TCP only, trust only (ignores Authentication frames, so a password server would hang), sslmode require/verify-* refused (checkSSLMode :197) |
| internal/replication/logicalreceiver.go | connect :265, handshake :707, queryRowsOn :499 (simple query, buffers all rows), RemoteCommandError :335, PublisherConn :676 (COPY TO STDOUT) | same auth/TLS limits; keeps only SQLSTATE and message |
| internal/replication/applylauncher.go | parseSubscriptionConninfo :652 | host, port, application_name only |
| internal/executor/subscription_options.go | ParseConninfo :534 (faithful keyword=value), keyword names :603-620, checkConninfoPassword :501 (2F003) | no URI, no defaults/env/service/passfile, no dispchar |
| internal/executor/fdw_validator.go | validateFDWOptions :60, closestMatch :113 (hint text) | runs only OID 2316; a user-defined validator is recorded but never invoked, so postgres_fdw_validator needs a dispatch hook here |

Missing everywhere outbound: pg_service, passfile, PG* env, hostaddr, host lists, unix sockets, TLS,
target_session_attrs, channel binding, SCRAM-PLUS, key pass-through, extended protocol, prepared
statements, cancel, notices, async. There is no dblink-like code.

Coverage of the asked features:

| Feature | goopg | lib/pq 1.12.3 | New client |
|---|---|---|---|
| all keywords + dispchar | names only | subset, no dispchar | full table from fe-connect.c ~:200-410 |
| service / passfile / env | no | yes | port |
| host list / hostaddr / unix | no | yes | port |
| sslmode, rootcert, cert/key | no | yes | crypto/tls |
| channel_binding, SCRAM-PLUS | no | no | tls-server-end-point |
| SCRAM-SHA-256 / md5 / password | server side only | yes | port |
| scram_client_key / scram_server_key, require_auth | no | no | required by use_scram_passthrough |
| target_session_attrs, load_balance_hosts | no | yes | port |
| text params, named prepared statements | no | names are synthetic | required |
| cancel, connection survives | no | no (closes the conn) | required |
| tx status, backend pid, server version, used-password | no | no accessor | required |
| notices, all error fields | no | Detail/Hint/Where yes | required |

### 1.3 Recommendation: a new package

Suggested `internal/libpq/client` (stdlib only: net, crypto/tls, crypto/hmac).

Why not lib/pq:
- It is used only by cmd/*, bench and test helpers; `go list -deps ./cmd/goopg` shows the server
  does not link it.
- On context cancel, watchCancel (conn_go18.go:95-133) marks the conn bad and closes it. PG needs
  the same connection afterwards for ROLLBACK TO / ABORT cleanup.
- No require_auth, channel_binding or scram keys; unknown keywords become startup GUCs.
- database/sql shape: no tx status, backend pid, server version, used-password, or pipelined commit.
- Error texts carry a "pq:" prefix; the regress output prints libpq texts.

Why not extend a replication client: both are trust-only and tied to CopyBoth. Better to move them
onto the new package later, which also fixes their missing password auth.

Reuse: FrameReader/FrameWriter, the SCRAM/SASLprep/MD5 primitives (export them), ParseConninfo and
the keyword table (move them; add dispchar, env, compiled default).
Suggested read model: one goroutine per call, `context.AfterFunc(ctx, func(){ conn.SetReadDeadline(past) })`,
then reset the deadline. A frame cut by the deadline must stay resumable: a reader that has consumed
half a frame loses sync. A permanent reader goroutine feeding a channel avoids that and also gives
IsBusy, parallel commit and peer-closed detection.

## 2. Transactions

### 2.1 State today
- No RegisterXactCallback/RegisterSubXactCallback equivalent. Nearest: ctx.OnCommitDDL,
  BasicSession.RecordSavepointUndo (session.go:1016, rollback only), Begin/EndLocalTransaction.
- `Context.CommitTransaction` (context.go:1409) is the usual commit funnel, but commitCopyTx
  (copy.go ~:120-127) and all rollbacks bypass it.
- Nest level = `1 + BasicSession.SavepointDepth()` (session.go:1000), 0 outside a transaction.
  Autocommit uses a throwaway NewAutocommitUndoSession per message (dispatch.go ~:303), so level 1.
- Isolation: `ctx.Tx.Isolation`. Do not use BasicSession.IsolationLevel() (session.go:340); it is the default.

### 2.2 Proposed hook (NEW)
Put `XactCallbacks` on connTxState and a pointer to it on executor.Context:
`Fire(XactEvent) error`, `FireSub(SubXactEvent, level int) error`. Keep per-transaction state in it
(`aborted`, `abortedLevel`) so ABORT fires once although Fail(), the abort defer and ROLLBACK all run.
Do not hang it on BasicSession: DetachPrepared (conn_tx.go:697) moves that session to the prepared xact.

PG order (xact.c): deferred triggers :2262, CallXactCallbacks(PRE_COMMIT) :2280, on-commit actions
:2311, notify :2329, SSI check :2339, commit record :2365, COMMIT callbacks :2407.
PREPARE: PRE_PREPARE :2556, PREPARE :2716. Abort: :2965. Subxact: PRE_COMMIT_SUB :5116, ABORT_SUB :5333.

### 2.3 Top-level sites

| # | Site | Event and note |
|---|---|---|
| 1 | dispatch.go:1285-1286 autocommit commit, simple protocol | PRE_COMMIT before, COMMIT after. CommandComplete already went out at :3888, see 2.5 |
| 2 | dispatch.go:218-227 abort defer | ABORT |
| 3 | dispatch.go:616-642 PLpgSQLCommitChain | PRE_COMMIT before :619, COMMIT after, ABORT at :618. On PRE_COMMIT error return it; the abort defer then handles it |
| 4 | dispatch.go:1173-1181 statement-end deferred unique failure | ABORT; the defer rolls back a second time, so the once-guard matters |
| 5 | dispatch.go:1206-1225 re-arm after a mid-message COMMIT | new transaction: reset the once-guard |
| 6 | dispatch_extended.go:612-613 autocommit commit, extended | PRE_COMMIT before, COMMIT after; return newExtendedQueryError with commit=false |
| 7 | dispatch_extended.go:216-232 abort defer | ABORT |
| 8 | txn_verb.go:366 TxCommit | PRE_COMMIT after the deferErr block and before RunOnCommitActions (:440); COMMIT after CommitTransaction (:516). If CommitTransaction fails: ABORT |
| 9 | txn_verb.go abortExplicitBlock (:130) | ABORT unless Fail() already fired it. Covers ROLLBACK, COMMIT of a failed block, deferred/on-commit/SSI failures |
| 10 | conn_tx.go:334 connTxState.Fail | ABORT at depth 0, else ABORT_SUB for the innermost level. See 2.4 |
| 11 | twophase.go:197, before the AccessedTempNamespace check | PRE_PREPARE. On error use the pattern already there (RollbackStmt into io.Discard, then writeQueryError 0A000) |
| 12 | twophase.go after logPrepare (:220, :243), both the SERIALIZABLE and the detach branch | PREPARE |
| 13 | twophase.go:375 abortForPrepareSSIFailure | ABORT |
| 14 | twophase.go:412 execFinalizePrepared | must fire nothing: COMMIT/ROLLBACK PREPARED is not this session's xact. It re-enters executeOneSimpleStmt with the parked connTxState, whose hook must be nil |
| 15 | copy.go:423, 449, 473 (COPY commits) | PRE_COMMIT/COMMIT. :473 ignores the commit error |
| 16 | copy.go:783 and :868 (COPY FROM STDIN end) | PRE_COMMIT/COMMIT. Both discard the commit error and then send CommandComplete; must become an error path |
| 17 | copy.go:279, 417, 439, 444, 467, 484, 495, 508, 800, 828, 850, 897, 919, 929 | ABORT. Route them through one helper. These paths send no DETAIL/HINT/CONTEXT |
| 18 | server.go:2121-2147 rollbackOpenTxnOnTeardown (:2140) | ABORT, before the connection cache is closed |
| 19 | operators_tx.go execCommit :131-245, execRollback :262-317 | legacy embedded/test path; server verbs use txn_verb.go. Fire for parity |

Fast-path function calls need no site of their own: handleFunctionCall (fastpath.go) lowers to a
SELECT through handleQueryOrCopy, so 1/2/10 cover it. No fdw use, no hook: apply_twophase.go:107-132,
subscription_refresh.go:323-368 and 462-487, database_ddl.go:1628-1765, role_ddl.go:267-288.

### 2.4 Fail(): the abort point for errors inside a block
PG aborts at error time, so remote transactions are rolled back before the client sends ROLLBACK.
Callers: dispatch.go:162, 1067, 1099, 1149, 1177; dispatch_extended.go:96; extended.go:513, 539;
fastpath.go:337; server.go:2376, 2442, 2541, 2556, 2573 (some via failExplicitBlock txn_verb.go:181).
- Fire only on the false-to-true transition of `failed`.
- Fail() holds c.mu; run the callback after unlocking, since it does network I/O.
- On the simple path writeQueryError has already written ErrorResponse and ReadyForQuery before Fail()
  runs, so a WARNING raised by abort cleanup would follow ReadyForQuery. In PG the order is
  ErrorResponse, abort cleanup (its warnings), ReadyForQuery. The hook must run between the two frames: in
  writeQueryError (internal/postmaster/query.go:678), after WriteErrorResponse and before
  ReadyForQueryAfterError, with Fail() as the backstop for callers that do not go through it.
  Autocommit has the same ordering issue: the abort defer (dispatch.go:218) also runs after both frames.

### 2.5 A PRE_COMMIT error must become an abort
- Explicit COMMIT: call `s.abortExplicitBlock(ctx, connTx)` and return txnVerbOutcome{Err: ...}, like the
  deferErr block. That block copies only DETAIL and position; add HINT and CONTEXT.
  extendedQueryErrorFromVerb (txn_verb.go:200) drops the context field too.
- Autocommit, extended: straightforward, the result is still buffered.
- Autocommit, simple: executeOneSimpleStmt writes the tag at dispatch.go:3888 before the commit at
  :1286. PG calls finish_xact_command before EndCommand for the last statement. Hold back the last
  statement's CommandComplete until the commit succeeded. This same defect is visible today
  (verified live): autocommit `insert into d values (1),(1)` on a DEFERRABLE INITIALLY DEFERRED key
  prints "INSERT 0 2" and then the 23505 error.
- :1286 renders commit errors as SystemError text only; use execErrCode/execErrDetailFields.
- During PRE_COMMIT the statement context may be cancelled. PG lets the remote COMMIT be
  interrupted; ABORT cleanup must use its own context (3.3).

### 2.6 Subtransactions

| Site | Event |
|---|---|
| operators_tx.go execSavepoint (PushSavepoint :545) | START_SUB (postgres_fdw ignores it) |
| operators_tx.go execRelease (ReleaseSavepoint :562) | PRE_COMMIT_SUB before the pop, once per level from the innermost to the named one. An error goes up as a statement error, then Fail() |
| operators_tx.go execRollbackTo (RollbackToSavepoint :591) | ABORT_SUB before the pop, once per level, skipping the one Fail() already aborted. Check first that the savepoint exists |
| txn_verb.go TxCommit with open savepoints | PG commits every open subxact first: PRE_COMMIT_SUB per level, then PRE_COMMIT |
| plpgsql_runtime.go:2697-2744 ExceptionBlock | NEW subtransaction, see below |

ROLLBACK TO clears `failed` before it runs (dispatch.go:691, extended.go:681), even when the
savepoint does not exist. Do not derive "already aborted" from that flag; use the hook's own state.

PL/pgSQL EXCEPTION: the body runs with no savepoint. Needed: AllocateSubXid + PushSavepoint around
TryBody, release on success, roll back to it on error before the handler runs. The code to share is
execSavepoint/execRelease/execRollbackTo; these currently demand InExplicitTransaction() and must
also work on the autocommit session. COMMIT inside such a block must raise 2D000.
Without it, a remote error caught by a handler leaves the remote transaction aborted: every later
remote statement in the transaction fails.

### 2.7 Other divergences that affect tests
- Extended protocol commits per Execute, not at Sync (server.go MsgSync only clears the pipelining
  flag), so a pipeline opens one remote transaction per Execute.
- CALL/DO with COMMIT over the extended protocol raises 2D000 (verified live); PLpgSQLCommitChain is
  installed only at dispatch.go:616.
- BEGIN after earlier statements in one message: placeholder rollback at txn_verb.go:286 needs ABORT
  if a remote connection was used.

### 2.8 Session end (on_proc_exit)
In runPostStartupLoop (server.go:2181) register `defer connTx.closeForeignConns()` just BEFORE
`defer s.rollbackOpenTxnOnTeardown(connTx, logger)` (:2308). LIFO then runs the rollback (ABORT) first.
Portals close before the rollback (defer right after :2308), so a cursor's remote CLOSE goes out while
the remote transaction is open. PG simply drops the sockets at exit: skip long cleanup there.

## 3. Errors, notices, cancellation

### 3.1 Errors
`executor.ExecError` (expr.go:53-61): Code, Message, Detail, Hint, Context, Pos, ConditionName.
Enough for pgfdw_report_error if Context is built as remote context + "\n" + "remote SQL command: ...".
It has no schema/table/column/constraint fields; PG's fdw does not forward those either.
Rendering: copy.go:1075-1115 (execErrCode, execErrDetailFields, execErrMsg), newExtendedQueryError copy.go:1119.
Paths that drop fields: dispatch.go:1286; all of handleCopyInFrame; COPY TO/NewCopyFromExecutor
(~:418, :485); the deferred/on-commit blocks in txn_verb.go; the statement-end unique block (dispatch.go:1183ff).

### 3.2 NOTICE and WARNING
Context.AddNotice :1425, AddNoticeFields :1441, AddWarning :1486, AddWarningWithHint :1500,
AddWarningWithHintInline :1509. Inline flush is wired at dispatch.go:548, 557, 573 and copy.go:347, 356.
Gaps: no variant carries CONTEXT ('W'), which pgfdw_report_error(WARNING) prints; the extended path
has no inline flush and loses notices when Execute fails (they travel in res.NoticeFrames).
Add one method taking all fields and wire it in dispatch.go, dispatch_extended.go and copy.go.

### 3.3 Cancellation
- `ectx.Ctx` is a context.Context, per query (server.go:2400 Query, :2580 Execute), cancelled by
  CancelRequest, pg_cancel_backend, pg_terminate_backend (parent ctx) and client EOF.
- statement_timeout: only dispatch.go:1122-1123. The extended path has none; verified live, pg_sleep(1)
  completes under statement_timeout=300ms with \bind.
- lock_timeout is separate (dispatch.go:1129) and correctly does not apply to remote reads.
- Error text: use `lockWaitCancelError(err)` (context.go:2115), which tells timeout from user cancel.
  Many operators hard-code "due to user request"; verified live, pg_sleep under statement_timeout
  reports that instead of "due to statement timeout". Do not copy that pattern.
- The connection must survive: return 57014, let ABORT / ABORT_SUB send the cancel request and drain.
- Cleanup must not use ectx.Ctx (already cancelled). Use context.WithTimeout(context.Background(), 30s);
  derive it from the server's shutdown context if immediate shutdown must interrupt it.
- Cursors: the portal has its own context (dispatch.go:4632) and fillCursor (cursor_portal.go) swaps in
  the FETCH's. Read ectx.Ctx on every fetch; never keep it from Open.

## 4. Learning that a server or user mapping changed

### 4.1 Today
- No syscache and no invalidation messages. The plan cache is dropped wholesale (planCache.Invalidate,
  plancache.go, called through ctx.OnCommitDDL).
- One process, one catalog.InMemory: a change is visible to every session at once, before commit, and
  is undone on rollback by the undo journal (catalog/undo_journal.go; foreignServers and userMappings
  are in captureRegistries).
- Types: ForeignServer catalog.go:21388, UserMapping :23785; both have stable OIDs. The mapping holds a
  role name and a server name, not OIDs.
- Mutators: RegisterForeignServer :21458, DropForeignServer :21489, RegisterUserMapping :23819,
  DropUserMapping :23854 (plus *DuringRecovery).
- DDL: operators_ddl.go CREATE SERVER :25969-26007, CREATE USER MAPPING :26068-26095, DROP SERVER
  :25093, DROP USER MAPPING :25182, DROP FDW CASCADE :25200ff. ACL changes: acl_sync.go:66.
- LookupForeignServer returns the live pointer, whose Options are changed in place under c.mu. Reading
  it unlocked is a data race.

### 4.2 DDL gaps (all verified live)
| Statement | goopg | PG |
|---|---|---|
| ALTER SERVER s1 OPTIONS (SET host 'b') | reports success, changes nothing (parser/ddl.go:9546-9578 discards the clauses) | applies |
| ALTER SERVER nosuch ... | reports success and CREATES an empty server | 42704 |
| CREATE SERVER s1 twice | second overwrites the options | 42710 |
| ALTER USER MAPPING ... | error: role "mapping" does not exist | applies |
| CREATE USER MAPPING twice | overwrites the options | 42710 |
| CREATE USER MAPPING ... SERVER nosuch | creates it with srvid 0 | 42704 |
| DROP SERVER with a mapping | drops it, the mapping stays orphaned | 2BP01 without CASCADE |
| IMPORT FOREIGN SCHEMA | syntax error | supported |

### 4.3 Recommendation
Store a fingerprint of all fields of the server row and of the mapping row in the cache entry (or keep
copies and compare), taken by a NEW accessor that copies both under RLock. Compare:
- in GetConnection;
- at the start of each statement, for all cached entries (PG handles messages at transaction start and
  at lock acquisition): differing or missing row and xact_depth 0 = disconnect now, else set invalidated;
- at transaction end (pgfdw_reset_xact_state closes invalidated entries).
Hook the sweep where ectx is built: dispatch.go (~:280-345), dispatch_extended.go (~:375-420), copy.go
(~:285); skip it when the cache is empty.
A generation counter stored inside the struct is not safe: the undo journal restores fields one by one,
so the old number could come back next to another session's newer option. A fingerprint misses only a
change that was fully reverted, which is harmless.
Remaining difference: another session's uncommitted ALTER SERVER is seen immediately.

## 5. Session state, roles, wait events, SCRAM keys

- Owner of the connection cache: connTxState (conn_tx.go:67), created at server.go:2198. Not
  BasicSession (see 2.2). Expose it as a pointer field on executor.Context, set in dispatch.go,
  dispatch_extended.go, copy.go (:285) and rollbackOpenTxnOnTeardown (server.go:2128).
- PL/pgSQL, CALL, trigger and portal contexts copy the Context by value, so a pointer propagates.
  NewWorkerContext (parallel_worker_ctx.go:60) does not copy it; leave it nil there.
  postgres_fdw sets no IsForeignScanParallelSafe callback, so its scans never run in workers.
- cursor_number / prep_stmt_number can live in the same struct.
- Superuser check: Server.roleIsSuperuser (session_role.go:29) or catalog.InMemory.IsSuperuser(oid)
  (catalog.go:7708). Current role: connTxState.effectiveRoleName (session_role.go).
- Database encoding: InMemory.DatabaseEncoding(name) (catalog.go:7100) returns the pg_enc number.
- postgres_fdw.application_name GUC: misc.Registry.Register (guc.go:622) with a Variable; session-level SET works
  through SessionRegistry. A registration at library load does not exist; register it statically or at
  CREATE EXTENSION / first handler use.
- Wait events: ActivityRegistry.WaitEventStart/End (registry.go:298, :318), reached as ectx.Activity +
  ectx.ProcNum. Custom names: RegisterCustomWaitEvent (registry.go:878). There is no "Extension" type:
  add WaitTypeExtension in activity.go:~34 and the code map at registry.go:740, and grow
  `waitTypeCodeString [10]string` (index 9 is taken by InjectionPoint).
  PG names: PostgresFdwConnect, PostgresFdwCleanupResult, PostgresFdwGetResult.
- SCRAM keys: not kept. ClientKey is a local in SCRAMServer.handleClientFinal (scram.go:375, `clientKey := xor(...)`);
  ServerKey is s.secret.ServerKey. Path to add: keep both on SCRAMServer after a good proof ->
  runSCRAM/Exchange return them (exchange.go:151, :35) -> Server.checkAuth (server.go:1957, returns bool) ->
  caller :1462 -> runPostStartupLoop (:1825, :2181) -> connTxState.
  Limit: when goopg stores a plaintext password, NewSCRAMSecret makes a fresh salt per login, so the keys
  match no remote verifier. Pass-through works only with a stored SCRAM verifier identical on both sides.
- TLS: goopg answers SSLRequest with 'N' (server.go:2046-2056). Outbound TLS is independent of that.
- Related: executor cannot scan foreign tables at all today (planner.go:5216, :5754 refuse a wrapper
  without handler), and the parse/validate hook for a named validator is missing (1.2).

## 6. Suggested order
1. Foreign DDL (4.2) and the validator hook. Testable without a remote server.
2. Client package with tests against real PG 18.3.
3. Hook struct + top-level sites, with CommandComplete held back on the simple path.
4. Subxact events and the PL/pgSQL EXCEPTION subtransaction (also fixes a wrong-result bug by itself).
5. Connection cache, cleanup, warnings with CONTEXT, statement_timeout on extended.
6. SCRAM pass-through, wait events, parallel commit/abort.

## 7. Not verified
- That the replication clients hang against a password server: read from code, not run.
- Line numbers marked ~ are from reading ranges and may be a few lines off.
- No performance measurement of the statement-start sweep.
