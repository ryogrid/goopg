package postmaster

import (
	"errors"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// M0132-S2: the BEGIN/COMMIT/ROLLBACK state machine, extracted verbatim from
// the simple-query dispatch arm that used to live inline in
// executeOneSimpleStmt (dispatch.go, "Transaction verbs:" block).
//
// Why an extraction and not a second implementation on the extended path:
// the arm carries a sequence no re-derivation would reproduce — the
// COMMIT-in-failed-block → ROLLBACK rule, the inline deferred FK/UNIQUE/
// EXCLUDE checks that exist precisely because this dispatch bypasses
// transactionOp.execCommit, the SSI pre-commit check, the deferred
// DROP INDEX / ATTACH PARTITION / INHERIT / DROP TABLE / DROP FUNCTION
// appliers, the enum-DDL undo, the Begin/EndLocalTransaction hooks and the
// pending enum/composite/range-type queues. M0132-S4's obligation ("prove
// the extended COMMIT runs the deferred sequence") is discharged by this
// being one function rather than two.
//
// Two asymmetries the signature absorbs:
//
//   - the simple path *promotes* a transaction that dispatch entry already
//     began, while the extended path reaches the verb before beginning
//     anything — so the transaction travels in ctx.Tx and the promotion is
//     conditional on autoCommitPtr being non-nil;
//   - the simple arm wrote its own wire frames. The helper writes none: it
//     returns what happened and each caller renders it in its own protocol's
//     shape (CommandComplete + ReadyForQuery on the simple path; the
//     extended path's own framing).
//
// This file is a pure refactor: the behaviour of the simple path is
// unchanged, which is the precondition M0132-S2 states before any new
// extended behaviour is switched on.

// txnVerbError is an error the caller must render as an ErrorResponse in its
// own protocol shape, carrying the SQLSTATE and the optional DETAIL/HINT/
// POSITION fields the inline arm used to pass to writeQueryError.
type txnVerbError struct {
	Code   errcodes.Code
	Msg    string
	Fields []libpq.ErrorField
}

func (e *txnVerbError) Error() string { return e.Msg }

// txnVerbOutcome is the decision applyTransactionVerb reached. Handled=false
// means the verb is not one this state machine owns (SAVEPOINT, ROLLBACK TO,
// RELEASE) and the caller must fall through to the executor, exactly as the
// inline arm did (M0097-0023).
type txnVerbOutcome struct {
	Handled bool
	// Warn asks the caller to emit the 25P01 "there is no transaction in
	// progress" WARNING before the command tag — PG's response to COMMIT or
	// ROLLBACK outside a block.
	Warn bool
	// Tag is the CommandComplete tag to write when Err is nil. Note it is
	// not always transactionTag(verb): a COMMIT in a failed block reports
	// "ROLLBACK".
	Tag string
	Err *txnVerbError
}

// noTransactionInProgressNotice is the WARNING PG emits for COMMIT/ROLLBACK
// issued outside a transaction block.
func noTransactionInProgressNotice() []libpq.ErrorField {
	return []libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "WARNING"},
		{Code: libpq.FieldSeverityNonLocal, Value: "WARNING"},
		{Code: libpq.FieldSQLState, Value: "25P01"},
		{Code: libpq.FieldMessage, Value: "there is no transaction in progress"},
	}
}

// setLocalOutsideBlockNotice is WarnNoTransactionBlock's 25P01 WARNING for a
// SET LOCAL statement issued outside a transaction block.
func setLocalOutsideBlockNotice() []libpq.ErrorField {
	return []libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "WARNING"},
		{Code: libpq.FieldSeverityNonLocal, Value: "WARNING"},
		{Code: libpq.FieldSQLState, Value: "25P01"},
		{Code: libpq.FieldMessage, Value: executor.SetLocalOutsideBlockMessage},
	}
}

// newTxnVerbError renders an executor error with every field it carries.
func newTxnVerbError(err error) *txnVerbError {
	return &txnVerbError{Code: execErrCode(err), Msg: execErrMsg(err), Fields: execErrDetailFields(err)}
}

// endExplicitBlock performs the teardown every terminal path of the arm
// shares: optionally undo enum DDL, release the per-connection explicit state,
// fire the EndLocalTransaction hook and clear the pending type-DDL queues. The
// inline arm repeated this block five times; keeping it one function is what
// makes the five paths verifiably identical.
//
// aborted is true on every path that ends in a ROLLBACK (an explicit
// ROLLBACK, a COMMIT in a failed block, a deferred-constraint or SSI abort, or
// a CommitTransaction error) and false only on a successful COMMIT. It is also
// the verb for EndLocalTransaction (0134-0001 P6/S15).
func (s *Server) endExplicitBlock(ctx *executor.Context, connTx *connTxState, aborted bool) {
	if aborted {
		// AtEOXact_GUC(false): role changes made inside the aborted
		// transaction revert (M0148-0001j3).
		connTx.RestoreTxRoleForRollback()
		executor.AbortRelStats(ctx)
	} else {
		// AtEOXact_PgStat_Relations: the block's insert / update / delete
		// counts become the backend's. Without it they waited for the next
		// autocommit write, and were then folded as committed. M0146-0205.
		executor.CommitRelStats(ctx)
	}
	connTx.End()
	if ctx.EndLocalTransaction != nil {
		ctx.EndLocalTransaction(!aborted)
	}
	ctx.PendingEnumValues = nil
	ctx.PendingCreatedEnums = nil
}

// abortExplicitBlock rolls the open block back: what it changed outside its
// heap rows is put back first, while its XID is still live
// (ProcessRollbackUndos), then the transaction and the block end. A COMMIT that
// fails aborts the same way (AbortTransaction).
func (s *Server) abortExplicitBlock(ctx *executor.Context, connTx *connTxState) {
	connTx.dropPortals()
	if sess := connTx.Session(); sess != nil {
		connTx.XactCallbacks.AbortSubs(sess.NestLevel(), 2)
		executor.ProcessRollbackUndos(ctx, sess)
	}
	_ = s.cfg.TxnMgr.Rollback(connTx.Tx())
	connTx.XactCallbacks.Abort()
	s.endExplicitBlock(ctx, connTx, true)
}

// abortedBlockMessage is the 25P02 text PostgreSQL raises for any statement
// issued while the current transaction block is aborted.
const abortedBlockMessage = "current transaction is aborted, commands ignored until end of transaction block"

// allowedInAbortedBlock reports whether a statement may run while the block is
// in the failed (25P02) state. PostgreSQL rejects EVERYTHING except the verbs
// that end (or unwind) the block — a constant `SELECT 1`, a `SHOW`, and a
// `SET` included; see xact.c's AbortCurrentTransaction / postgres.c's
// TBLOCK_ABORT handling.
//
// upper is the whitespace-normalised, upper-cased statement text (the form
// both protocols' fast-path switches already compute). Matching on text rather
// than on a parsed node is what lets the gate sit AHEAD of the fast paths that
// answer `SELECT 1` / `SHOW` / `SET` without ever parsing — the hole
// M0132-S1 found on the simple path and pinned in
// TestM0132S1_ConstantSelectBypassesTheAbortedBlockGate.
//
// The two-phase verbs are allowed for the reason dispatch.go's per-statement
// gate allows them: PG's PREPARE TRANSACTION on an aborted block silently
// rolls back, and COMMIT/ROLLBACK PREPARED of an unknown gid reports "does not
// exist" rather than 25P02.
func allowedInAbortedBlock(upper string) bool {
	// Empty statements (";" alone after normalizeSimpleQuery strips it, or a
	// whitespace-only query) are not commands at all: upstream's 25P02 check
	// sits inside exec_simple_query's per-parsetree loop, so a statement that
	// parses to nothing never reaches it — EmptyQueryResponse is returned even
	// in the aborted state (bug #17983 regression coverage in upstream
	// psql.sql exercises exactly this). M0134-0155.
	if strings.Trim(upper, "; \t") == "" {
		return true
	}
	for _, p := range []string{"COMMIT", "ROLLBACK", "ABORT", "END", "PREPARE TRANSACTION"} {
		if upper == p || strings.HasPrefix(upper, p+" ") || strings.HasPrefix(upper, p+";") {
			return true
		}
	}
	return false
}

// failExplicitBlock marks an open explicit block aborted after an error.
// PostgreSQL aborts the block from its top-level error handler (postgres.c),
// so ANY error inside a block aborts it — parse and plan errors included, not
// only executor errors. M0132-S5.
//
// Where the connection's writer aborts after an ErrorResponse, that does it.
func failExplicitBlock(connTx *connTxState) {
	if connTx != nil && connTx.InExplicit() && !connTx.abortsOnError {
		connTx.Fail()
	}
}

// verbWarnFields renders the state machine's Warn flag as the NoticeResponse
// field set the extended protocol carries on extendedQueryResult. Nil when
// the outcome carries no warning.
func verbWarnFields(out txnVerbOutcome) []libpq.ErrorField {
	if !out.Warn {
		return nil
	}
	return noTransactionInProgressNotice()
}

// extendedQueryErrorFromVerb renders a txnVerbError in the extended
// protocol's error shape. The structured DETAIL/HINT/POSITION fields the
// deferred-constraint and SSI failures carry would otherwise be dropped —
// they are the whole reason the state machine returns a typed error instead
// of a bare `error`.
func extendedQueryErrorFromVerb(ve *txnVerbError) *extendedQueryError {
	qerr := &extendedQueryError{Code: ve.Code, Message: ve.Msg}
	for _, f := range ve.Fields {
		switch f.Code {
		case libpq.FieldDetail:
			qerr.Detail = f.Value
		case libpq.FieldHint:
			qerr.Hint = f.Value
		case libpq.FieldPosition:
			if p, err := strconv.Atoi(f.Value); err == nil && p > 0 {
				qerr.Position = p
			}
		case libpq.FieldWhere:
			qerr.Context = f.Value
		case libpq.FieldSchema:
			qerr.Object.Schema = f.Value
		case libpq.FieldTable:
			qerr.Object.Table = f.Value
		case libpq.FieldColumn:
			qerr.Object.Column = f.Value
		case libpq.FieldDataType:
			qerr.Object.DataType = f.Value
		case libpq.FieldConstraint:
			qerr.Object.Constraint = f.Value
		}
	}
	return qerr
}

// writeBackConnTxState persists the per-connection state a statement may have
// mutated back onto the connection, so it survives to the next message. The
// simple path does exactly this at the foot of its per-statement loop
// (dispatch.go); before M0132-S2 the extended path had no explicit block to
// carry state across, so it did not need to.
func (s *Server) writeBackConnTxState(ctx *executor.Context, connTx *connTxState) {
	if connTx == nil {
		return
	}
	// Carry the session's ON COMMIT {DELETE ROWS|DROP} registrations across
	// messages: an autocommit CREATE TEMP TABLE ... ON COMMIT ... runs in a
	// message-scoped throwaway session (dispatch.go) whose registrations must
	// survive to a later explicit COMMIT. M0134-0072.
	if bs, ok := ctx.Session.(*executor.BasicSession); ok {
		connTx.OnCommitActions = bs.OnCommitActions()
	}
	// Pending type-DDL undo state is written back ONLY while an explicit
	// transaction is open — see dispatch.go's identical guard for why an
	// autocommit statement must not leak its pending set onto the connection.
	if connTx.InExplicit() {
		connTx.PendingEnumValues = ctx.PendingEnumValues
		connTx.PendingCreatedEnums = ctx.PendingCreatedEnums
	}
}

// applyTransactionVerb is applyVerb with AND CHAIN: the next block has the characteristics
// of the one that ends.
func (s *Server) applyTransactionVerb(ctx *executor.Context, connTx *connTxState, txNode *optimizer.Transaction, autoCommitPtr *bool) txnVerbOutcome {
	if !txNode.Chain {
		return s.applyVerb(ctx, connTx, txNode, autoCommitPtr)
	}
	if connTx == nil || !connTx.InExplicit() {
		return txnVerbOutcome{Handled: true, Err: &txnVerbError{Code: "25P01",
			Msg: transactionTag(txNode.Verb) + " AND CHAIN can only be used in transaction blocks"}}
	}
	ctx.Tx = connTx.Tx()
	modes := ctx.XactModes()
	if connTx.IsFailed() && connTx.Session().SavepointDepth() == 0 {
		// The abort has put the characteristics back (AtEOXact_GUC).
		modes = ctx.DefaultXactModes()
	}
	out := s.applyVerb(ctx, connTx, txNode, autoCommitPtr)
	if out.Err != nil {
		return out
	}
	tx, err := s.cfg.TxnMgr.Begin(modes.Isolation, ctx.ProcNum)
	if err != nil {
		return txnVerbOutcome{Handled: true, Err: newTxnVerbError(err)}
	}
	connTx.XactCallbacks.Begin()
	connTx.Begin(tx)
	ctx.Tx, ctx.Snap, ctx.Session = tx, s.cfg.TxnMgr.FreshSnapshot(), connTx.Session()
	ctx.UseCommandIDs(connTx.Session())
	ctx.SetXactModes(modes)
	if ctx.BeginLocalTransaction != nil {
		ctx.BeginLocalTransaction()
	}
	return out
}

// applyVerb drives the per-connection explicit transaction state
// machine for BEGIN/COMMIT/ROLLBACK (M0096-0005). BEGIN promotes the current
// auto-commit transaction into a persistent explicit one; COMMIT/ROLLBACK
// finalise it and release the session-level state.
func (s *Server) applyVerb(ctx *executor.Context, connTx *connTxState, txNode *optimizer.Transaction, autoCommitPtr *bool) txnVerbOutcome {
	switch txNode.Verb {
	case optimizer.TxBegin:
		if connTx != nil && !connTx.InExplicit() && autoCommitPtr != nil {
			// StartTransaction's XactReadOnly, then the BEGIN's own READ
			// ONLY / READ WRITE item; READ WRITE is refused during recovery
			// (check_transaction_read_only), and the BEGIN fails with no
			// block entered. M0149-0009a.
			readOnly, roErr := executor.BeginReadOnlyMode(ctx, txNode.ReadOnly, txNode.ReadWrite)
			if roErr != nil {
				code, msg := errcodes.SystemError, roErr.Error()
				var ee *executor.ExecError
				if errors.As(roErr, &ee) {
					code, msg = errcodes.Code(ee.Code), ee.Message
				}
				return txnVerbOutcome{Handled: true, Err: &txnVerbError{Code: code, Msg: msg}}
			}
			// M0104-0008: honour `BEGIN ISOLATION LEVEL <level>`. The
			// auto-commit tx allocated at dispatch entry was created at
			// the session default (typically READ COMMITTED); when the
			// BEGIN carries an explicit isolation level we must replace
			// it with a fresh tx at the requested level so SSI hooks
			// (`ssiActive` predicates on `tx.Isolation`) fire correctly
			// for the remainder of the explicit block.
			if txNode.IsolationLevel != "" {
				parsedLvl, perr := transam.ParseIsolationLevel(txNode.IsolationLevel)
				if perr != nil {
					return txnVerbOutcome{Handled: true, Err: &txnVerbError{Code: errcodes.SyntaxError, Msg: perr.Error()}}
				}
				if parsedLvl != ctx.Tx.Isolation {
					// Roll back the placeholder auto-commit tx so it does
					// not consume an XID / leak SSI bookkeeping.
					_ = s.cfg.TxnMgr.Rollback(ctx.Tx)
					connTx.XactCallbacks.Abort()
					connTx.XactCallbacks.Begin()
					newTx, berr := s.cfg.TxnMgr.Begin(parsedLvl, ctx.ProcNum)
					if berr != nil {
						return txnVerbOutcome{Handled: true, Err: &txnVerbError{Code: errcodes.SystemError, Msg: berr.Error()}}
					}
					ctx.Tx = newTx
					// PG-parity: for RR/SSI the snapshot is captured at the FIRST
					// real statement after BEGIN, not at BEGIN time. For RC, the
					// snapshot is refreshed per-statement anyway, so timing does
					// not matter. Leaving state.firstSnapshot unset here allows
					// the per-dispatch SnapshotFor call at line 171 to capture it
					// at first-statement time. M0100-0001.
					if parsedLvl == transam.IsolationReadCommitted {
						snap, serr := s.cfg.TxnMgr.SnapshotFor(newTx)
						if serr != nil {
							_ = s.cfg.TxnMgr.Rollback(newTx)
							return txnVerbOutcome{Handled: true, Err: &txnVerbError{Code: errcodes.SystemError, Msg: serr.Error()}}
						}
						ctx.Snap = snap
					}
				}
			}
			// Capture the throwaway autocommit session's (if any) pending
			// DDL-create undo list BEFORE connTx.Begin() lazily allocates the
			// real BasicSession below — otherwise a `CREATE TABLE t1(...);
			// BEGIN; ...; ROLLBACK` compound batch silently drops t1's undo
			// entry: the throwaway session that recorded it (wired at dispatch
			// entry because no explicit transaction existed yet) is discarded
			// in favour of connTx's brand-new session, so a later ROLLBACK in
			// the same message can no longer undo t1 via ProcessRollbackUndos
			// (root-0024 residual: "compound batch still loses t1's undo entry").
			var priorDDLCreates []executor.DDLUndoEntry
			var priorOnCommit []executor.OnCommitAction
			var priorSess *executor.BasicSession
			if bs, ok := ctx.Session.(*executor.BasicSession); ok && bs != nil {
				priorDDLCreates = bs.TakePendingDDLCreates()
				priorSess = bs
				// Same transfer for ON COMMIT registrations: the throwaway
				// autocommit session was seeded (dispatch.go) with the
				// connection's persisted list — including a DELETE ROWS entry
				// registered by an EARLIER message's autonomous CREATE TEMP
				// TABLE — so a BEGIN that swaps it for connTx's fresh
				// persistent session must carry the list across, or the later
				// COMMIT sees zero actions (temp.sql's autonomous-ON-COMMIT
				// case). M0134-0072.
				priorOnCommit = bs.OnCommitActions()
			}
			// Promote the current auto-commit transaction to explicit.
			*autoCommitPtr = false
			connTx.setAbortXact(nil)
			commandIDs := ctx.CommandIDs()
			connTx.Begin(ctx.Tx)
			// connTx.Begin lazily creates the BasicSession; when BEGIN is the
			// first statement of a multi-statement simple-query message the
			// session did not exist at dispatch entry (ectx.Session was wired
			// nil), so a later same-batch SAVEPOINT/transaction op would fail
			// with "transaction statements require Session in Context". Re-wire
			// the now-live session for the remainder of the batch. M0118-0009.
			if sess := connTx.Session(); sess != nil {
				ctx.Session = sess
				// The rest of the message and the next ones go on counting where
				// the statements before BEGIN stopped.
				sess.SetCommandIDs(commandIDs)
				ctx.UseCommandIDs(sess)
				for _, e := range priorDDLCreates {
					sess.RecordDDLCreate(e)
				}
				if priorSess != nil {
					sess.AdoptCatalogUndos(priorSess)
				}
				sess.SetOnCommitActions(priorOnCommit)
			}
			// The modes that START TRANSACTION / BEGIN gives, also for the
			// GetSafeSnapshot deferral of a SERIALIZABLE READ ONLY DEFERRABLE
			// transaction. M0118-0001 (read-only-anomaly-3).
			modes := ctx.XactModes()
			modes.ReadOnly, modes.Deferrable = readOnly, modes.Deferrable || txNode.Deferrable
			ctx.SetXactModes(modes)
			if ctx.BeginLocalTransaction != nil {
				ctx.BeginLocalTransaction()
			}
		}
		return txnVerbOutcome{Handled: true, Tag: transactionTag(txNode.Verb)}
	case optimizer.TxCommit:
		if connTx != nil && connTx.InExplicit() {
			// COMMIT in a failed transaction → PostgreSQL semantics: issue
			// a WARNING and ROLLBACK instead of committing. M0100-0005.
			if connTx.IsFailed() {
				// COMMIT in a failed transaction block → ROLLBACK (PG semantics).
				// It is a real ROLLBACK, so it must undo the in-memory DDL
				// creates first, exactly like the TxRollback arm below: those
				// registrations are not transactional, so skipping this left a
				// `BEGIN; CREATE TABLE t; <error>; COMMIT;` table alive in the
				// catalog while its pg_class/pg_attribute rows were rolled
				// back (review/260831-2 CP-1).
				s.abortExplicitBlock(ctx, connTx)
				return txnVerbOutcome{Handled: true, Tag: "ROLLBACK"}
			}
			explicitTx := connTx.Tx()
			// Deferred constraints and open cursors; a failure aborts the
			// transaction exactly as PG reports it at COMMIT.
			if err := s.preCommit(ctx, connTx, false); err != nil {
				s.abortFailedCommit(ctx, connTx)
				return txnVerbOutcome{Handled: true, Err: newTxnVerbError(err)}
			}
			// M0134-0072: ON COMMIT {DELETE ROWS|DROP} pass for temp tables
			// (the simple-query dispatch bypasses transactionOp.execCommit, so
			// the pass must be re-run here). Mirrors xact.c:2311
			// (PreCommit_on_commit_actions), before the SSI check (:2339) and
			// TxnMgr.Commit (:2365). A failure aborts the commit exactly like
			// the deferred-check block above; ROLLBACK deliberately never fires
			// ON COMMIT actions (PG's AtAbort has no pass).
			if sess := connTx.Session(); sess != nil {
				if ocErr := executor.RunOnCommitActions(ctx, sess); ocErr != nil {
					// A failed COMMIT aborts the transaction exactly like a
					// ROLLBACK (PG's AbortTransaction runs on COMMIT failure
					// too), so the DDL creates made in the block — including
					// the temp tables whose ON COMMIT action just failed —
					// must be undone BEFORE TxnMgr.Rollback (ProcessRollback
					// Undos needs the catalog entries live to find them).
					// Without this, the tables persist with a stale ON COMMIT
					// registration and a LATER commit fires the same FK error
					// again (temp.sql's temptest3/temptest4 case). M0134-0072.
					s.abortFailedCommit(ctx, connTx)
					return txnVerbOutcome{Handled: true, Err: newTxnVerbError(ocErr)}
				}
			}
			// M0104-0008: SSI pre-commit dangerous-structure check.
			// The executor's transactionOp.execCommit invokes this for
			// COMMIT routed through the executor; the simple-query
			// dispatch bypasses execCommit and goes straight to
			// TxnMgr.Commit, so the check must be re-invoked here for
			// `BEGIN ISOLATION LEVEL SERIALIZABLE ... COMMIT` to abort
			// with SQLSTATE 40001 when a dangerous rw-structure is
			// detected. Returns nil for RC/RR / write-less SERIALIZABLE.
			if explicitTx.Isolation == transam.IsolationSerializable && explicitTx.Handle != 0 {
				if ssiErr := s.cfg.TxnMgr.PreCommitCheckForSerializationFailure(explicitTx.Handle); ssiErr != nil {
					// SSI failure: rollback.
					s.abortFailedCommit(ctx, connTx)
					// Primary message is the bare upstream errmsg; the reason
					// code rides in DETAIL (predicate.c parity). isolationtester
					// and psql print only the errmsg line.
					var ssiFields []libpq.ErrorField
					if sfe, ok := ssiErr.(*transam.SerializationFailureError); ok {
						if d := sfe.Detail(); d != "" {
							ssiFields = append(ssiFields,
								libpq.ErrorField{Code: libpq.FieldDetail, Value: d},
								libpq.ErrorField{Code: libpq.FieldHint, Value: "The transaction might succeed if retried."})
						}
					}
					return txnVerbOutcome{Handled: true, Err: &txnVerbError{
						Code:   "40001",
						Msg:    "could not serialize access due to read/write dependencies among transactions",
						Fields: ssiFields,
					}}
				}
			}
			if err := ctx.CommitTransaction(explicitTx); err != nil {
				s.abortFailedCommit(ctx, connTx)
				return txnVerbOutcome{Handled: true, Err: newTxnVerbError(err)}
			}
			connTx.XactCallbacks.Commit()
			// Publish NOTIFYs buffered by this explicit transaction now that it
			// has committed — BEFORE connTx.End() discards the buffer. Delivery
			// to this session happens at the trailing ReadyForQuery via
			// deliverNotifications. M0118-0009 (async-notify).
			s.publishPendingNotify(connTx)
			s.endExplicitBlock(ctx, connTx, false)
			// Leave *autoCommitPtr = false so the caller does NOT attempt
			// a second TxnMgr.Commit on the already-committed transaction.
			return txnVerbOutcome{Handled: true, Tag: transactionTag(txNode.Verb)}
		}
		// COMMIT outside an explicit transaction: emit warning.
		return txnVerbOutcome{Handled: true, Warn: true, Tag: transactionTag(txNode.Verb)}
	case optimizer.TxRollback:
		if connTx != nil && connTx.InExplicit() {
			// Undo DDL creates, TRUNCATE page snapshots, and RESTART IDENTITY
			// before TxnMgr.Rollback so catalog lookups still work.
			// ON COMMIT actions never fire on ROLLBACK (PG's AtAbort has no
			// ON-COMMIT pass); the per-session registrations are deliberately
			// left untouched — a stale entry left by a rolled-back CREATE is
			// skipped at the next commit because the relation no longer
			// exists (OIDs are monotonic and never reused). M0134-0072.
			s.abortExplicitBlock(ctx, connTx)
			// Leave *autoCommitPtr = false to avoid a second rollback attempt.
			return txnVerbOutcome{Handled: true, Tag: transactionTag(txNode.Verb)}
		}
		// ROLLBACK outside an explicit transaction: emit warning.
		return txnVerbOutcome{Handled: true, Warn: true, Tag: transactionTag(txNode.Verb)}
	}
	// SAVEPOINT, ROLLBACK TO, and RELEASE are not owned by this state
	// machine: the caller falls through to BuildFastIterator so
	// execSavepoint / execRollbackTo / execRelease run properly (M0097-0023).
	return txnVerbOutcome{}
}

// sessionDefaultIsolation is the isolation level a new transaction starts at:
// xact.c StartTransaction sets XactIsoLevel = DefaultXactIsoLevel, the
// session's default_transaction_isolation, for every transaction -- autocommit
// statements, explicit blocks before any BEGIN ISOLATION LEVEL, and the
// transactions a procedure's COMMIT starts. READ UNCOMMITTED runs as READ
// COMMITTED, as in PG. M0095-0004i12.
func sessionDefaultIsolation(sess *misc.SessionRegistry) transam.IsolationLevel {
	if sess == nil {
		return transam.IsolationReadCommitted
	}
	_, eff, ok := sess.Get("default_transaction_isolation")
	if !ok {
		return transam.IsolationReadCommitted
	}
	lvl, err := transam.ParseIsolationLevel(eff)
	if err != nil {
		return transam.IsolationReadCommitted
	}
	return lvl
}

// statementSnapshot returns the snapshot a statement (or simple-query
// message) starts with. READ COMMITTED takes a fresh one; a REPEATABLE READ /
// SERIALIZABLE transaction returns its pinned snapshot, pinning it now when
// the statement takes a snapshot (takesSnapshot). An RR/SSI transaction with
// no pinned snapshot yet, running a statement that takes none (BEGIN, SET,
// SHOW), gets an unpinned fresh snapshot, so the transaction snapshot is
// taken at its first real statement as in PG (GetTransactionSnapshot), not
// at BEGIN. M0095-0004i12.
func (s *Server) statementSnapshot(tx transam.Transaction, takesSnapshot bool) (transam.Snapshot, error) {
	if !takesSnapshot && tx.Isolation != transam.IsolationReadCommitted && !s.cfg.TxnMgr.HasTransactionSnapshot(tx) {
		return s.cfg.TxnMgr.FreshSnapshot(), nil
	}
	return s.cfg.TxnMgr.SnapshotFor(tx)
}
