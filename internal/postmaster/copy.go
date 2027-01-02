package postmaster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// errCopyInRead marks a read failure, or the client's Terminate, while an
// inline COPY FROM STDIN waited for data.
var errCopyInRead = errors.New("COPY FROM STDIN")

// copyInState carries the per-connection state for an in-flight
// COPY FROM STDIN. Either fromExec is non-nil (executor-backed path,
// when Server has Catalog/Pool/TxnMgr configured) and lineBuf gathers
// CopyData fragments into newline-terminated rows, or fromExec is
// nil (legacy path) and rows tracks the upstream-style row count by
// counting newlines.
type copyInState struct {
	// Legacy path (no storage configured).
	rows       int64
	partialRow bool

	// Executor path.
	fromExec *executor.CopyFromExecutor
	lineBuf  []byte
	own      *ownXact // the COPY's transaction; not open inside a block
	// stmtDone ends the statement's context, before the commit.
	stmtDone func()
	// onDone saves the COPY's session state (sequence currval/lastval) back
	// to the connection once the CopyIn stream ends, however it ends.
	onDone func()
	// endQuery ends the message's context. A cancel request reaches the COPY
	// through it until then.
	endQuery func()
	// onSuccess, when set, runs when the COPY succeeds, before its
	// ReadyForQuery (log_statement_stats).
	onSuccess func()
	// extended marks a COPY FROM STDIN started by an extended-protocol
	// Execute: its end writes no ReadyForQuery (the client's Sync does),
	// and a failure sets failed so the message loop skips to that Sync.
	// M0095-0004c4.
	extended bool
	failed   bool
}

// copyExt is the extended-protocol mode of a COPY started by Execute (nil
// for a simple Query): no ReadyForQuery after the COPY ends, and failed
// records that an ErrorResponse went out. M0095-0004c4.
type copyExt struct {
	failed bool
}

// readyForQuery writes the simple protocol's ReadyForQuery; an extended
// COPY leaves it to the client's Sync.
func (e *copyExt) readyForQuery(w *libpq.FrameWriter) error {
	if e != nil {
		return nil
	}
	return w.ReadyForQuery()
}

// copyQueryError is writeQueryError for a COPY in either protocol: the
// extended one writes the ErrorResponse alone and marks the failure.
func (s *Server) copyQueryError(w *libpq.FrameWriter, e *copyExt, code errcodes.Code, msg string, extra ...libpq.ErrorField) error {
	if e == nil {
		return s.writeQueryError(w, code, msg, extra...)
	}
	e.failed = true
	fields := []libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "ERROR"},
		{Code: libpq.FieldSeverityNonLocal, Value: "ERROR"},
		{Code: libpq.FieldSQLState, Value: string(code)},
		{Code: libpq.FieldMessage, Value: msg},
		{Code: libpq.FieldRoutine, Value: "postmaster.handleExecuteFrame"},
	}
	return w.WriteErrorResponse(append(fields, extra...))
}

// readyForQuery / readyForQueryAfterError end a COPY FROM STDIN: a simple
// Query's ends with ReadyForQuery, an extended Execute's does not.
func (st *copyInState) readyForQuery(w *libpq.FrameWriter) error {
	if st.extended {
		return nil
	}
	return w.ReadyForQuery()
}

func (st *copyInState) readyForQueryAfterError(w *libpq.FrameWriter) error {
	if st.extended {
		st.failed = true
		return nil
	}
	return w.ReadyForQueryAfterError()
}

// errCopyProtocolSyncLost ends the connection: a message other than
// CopyData/CopyDone/CopyFail/Flush/Sync arrived during COPY FROM STDIN.
var errCopyProtocolSyncLost = errors.New("protocol synchronization was lost during COPY FROM STDIN")

// succeeded runs onSuccess.
func (st *copyInState) succeeded() {
	if st.onSuccess != nil {
		st.onSuccess()
	}
}

func (s *Server) handleQueryOrCopy(ctx context.Context, r *libpq.FrameReader, w *libpq.FrameWriter, sess *misc.SessionRegistry, payload []byte, connTx *connTxState, prepStmts *preparedStatements) (*copyInState, error) {
	q, err := extractCString(payload)
	if err != nil {
		if err := s.writeQueryError(w, errcodes.ProtocolViolation,
			fmt.Sprintf("malformed Query message: %v", err)); err != nil {
			return nil, err
		}
		return nil, nil
	}
	w.Statement = q
	_, matchable, upper, empty := normalizeSimpleQuery(q)
	// Multi-statement simple-query batches (psql's `\;`-joined commands
	// arrive as a single Query message with internal ';') must go through
	// the multi-statement dispatcher even when the first statement is a
	// COPY — otherwise dispatchCopyViaExecutor's single-statement guard
	// rejects them with "expected exactly one COPY statement". The
	// dispatcher runs each COPY inline via runInlineCopy. M0097-0024.
	multiStatement := strings.ContainsRune(matchable, ';')
	// Inside a transaction block the COPY belongs to the block's transaction,
	// and it is refused in an aborted one. The dispatcher does both; the path
	// below runs a transaction of its own. M0146-0205.
	inBlock := s.cfg.hasStorage() && connTx != nil && connTx.InExplicit()
	if empty || !strings.HasPrefix(upper, "COPY ") || multiStatement || inBlock {
		if err := s.handleQuery(ctx, r, w, sess, payload, connTx, prepStmts); err != nil {
			return nil, err
		}
		return nil, nil
	}

	// Try the real path first whenever the server has storage
	// configured. The planner does its own SQLSTATE-aligned errors
	// (42P01, 42703, 42601, 0A000); the wire layer just forwards
	// them.
	// exec_simple_query logs a COPY like any other statement
	// (log_statement), including one a logical-replication walsender's
	// table sync runs (tablesync's copy_table).
	stmtStart := time.Now()
	wasLogged := s.logStatement("simple", strings.TrimSpace(q), sess, connTx)
	defer s.logDuration(stmtStart, wasLogged, "simple", strings.TrimSpace(q), sess, connTx)

	if s.cfg.hasStorage() {
		st, err := s.dispatchCopyViaExecutor(ctx, w, matchable, connTx, sess)
		if err != nil {
			return nil, err
		}
		return st, nil
	}

	// Fallback: the v0 string-matching path that ships when the
	// server has no catalog/pool/mvcc handles. Useful for the
	// protocol-only tests and for early integration where storage
	// hasn't been wired up yet.
	switch {
	case strings.HasSuffix(upper, "TO STDOUT"):
		return s.handleCopyToStdoutQuery(w, matchable)
	case strings.Contains(upper, " FROM STDIN"):
		if err := w.WriteCopyInResponse(0, nil); err != nil {
			return nil, err
		}
		return &copyInState{}, nil
	default:
		if err := s.writeQueryError(w, errcodes.FeatureNotSupported,
			fmt.Sprintf("COPY shape not supported by goopg v0: %q", matchable)); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

// dispatchCopyViaExecutor parses + plans the COPY statement and
// either streams rows out (CopyTo) or arms the connection's CopyIn
// frame consumer (CopyFrom), in a transaction of its own unless a block is
// open. connTx is the
// connection's transaction state (may be nil). A simple-protocol COPY inside
// a transaction block goes through the dispatcher instead (handleQueryOrCopy).
func (s *Server) dispatchCopyViaExecutor(ctx context.Context, w *libpq.FrameWriter, sql string, connTx *connTxState, sess *misc.SessionRegistry, ext ...*copyExt) (*copyInState, error) {
	var e *copyExt
	if len(ext) > 0 {
		e = ext[0]
	}
	stmts, err := parser.Parse(sql)
	if err != nil {
		// Render parser syntax errors the same way the main simple-query
		// path does: strip the internal " (byte N)" suffix and attach the
		// Position field so psql shows `LINE n:` with a caret. Without
		// this the COPY path leaked e.g. `syntax error at or near "from"
		// (byte 27)` and no caret. M0097-0024.
		msg, extra := syntaxErrorMsg(err)
		code := syntaxErrorCode(err)
		if err := s.copyQueryError(w, e, code, msg, extra...); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if len(stmts) != 1 {
		if err := s.copyQueryError(w, e, errcodes.SyntaxError, "expected exactly one COPY statement"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if cs, ok := stmts[0].(*parser.CopyStmt); ok {
		who := executor.NewContext()
		who.Catalog = s.cfg.Catalog
		if connTx != nil {
			connTx.syncRoleTo(who)
		}
		if err := executor.CheckCopyServerAccess(who, cs); err != nil {
			return nil, s.copyQueryError(w, e, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
		}
	}
	// Resolve the plan through the SAME per-database scoping batch dispatch
	// uses (dispatch.go's PlanCatalog site, M0122-0007 slice 4c): a
	// search-path-aware catalog wrapper carrying the connecting database's
	// real pg_database.oid, plus the session's planner settings. A raw
	// s.cfg.Catalog keys relation lookup off DefaultDBOid's namespace, so
	// `COPY t1 TO STDOUT` in a CREATE DATABASE–created database raised 42P01
	// while SELECT in the same session saw the row (M0122-0015a).
	connDBName := ""
	if connTx != nil {
		connDBName = connTx.DBName
	}
	planCat := sessionPlanCatalog(sess, s.cfg.Catalog, resolveConnDBOid(s.cfg.Catalog, connDBName))
	stmtCtx, commitCtx, stmtCancel := statementContext(ctx, sess)
	streaming := false
	defer func() {
		if !streaming {
			stmtCancel()
		}
	}()
	lockEpoch := executor.ExclusiveLockEpoch()
	node, err := optimizer.PlanWithSettings(stmts[0], planCat, sessionPlannerSettings(sess).WithContext(stmtCtx))
	// Such a COPY is planned below, once ectx exists.
	needsSession := errors.Is(err, optimizer.ErrFdwSessionRequired)
	if err != nil && !needsSession {
		if err := askForRefusedData(w, stmts[0], err); err != nil {
			return nil, err
		}
		code, msg := planErrorFields(err)
		// Carry any planner hint (e.g. "Try the COPY (SELECT ...) TO
		// variant." for a COPY-from-view rejection) onto the wire.
		if err := s.copyQueryError(w, e, code, msg, planErrorHintFields(err)...); err != nil {
			return nil, err
		}
		return nil, nil
	}
	plan, ok := node.(*optimizer.Copy)
	if !ok && !needsSession {
		// Wire layer routed this here only because the SQL starts
		// with "COPY "; if the planner returned something else, the
		// SQL was a non-COPY statement that happened to start with
		// the COPY keyword (none exist today, but future-proofed).
		if err := s.copyQueryError(w, e, errcodes.FeatureNotSupported, "expected COPY statement"); err != nil {
			return nil, err
		}
		return nil, nil
	}

	// The COPY's own auto-commit transaction lives on the connection's OWN
	// ProcArray slot (connTx.ProcNum), which nothing else uses outside a
	// transaction block. Without connection state the manager picks a slot.
	// M0132-S7, M0146-0205.
	own := &ownXact{s: s, connTx: connTx, sess: sess}
	if connTx != nil {
		own.slot = []int32{connTx.ProcNum}
	}
	var prior *executor.Context
	if connTx != nil && connTx.InExplicit() {
		own.tx = connTx.Tx() // an extended-protocol COPY joins the block
	} else if x, last := connTx.takePipeline(); x != nil {
		own, prior = x, last // or the pipeline
	} else if err := own.begin(); err != nil {
		return nil, s.copyQueryError(w, e, errcodes.SystemError, err.Error())
	} else {
		sess.BeginImplicitTransaction(false)
	}
	stmtDone := func() {}
	defer func() {
		if !streaming {
			stmtDone()
			if connTx == nil || connTx.pipeline != own {
				own.abort() // unless it has ended
			}
		}
	}()
	snap, err := s.cfg.TxnMgr.SnapshotFor(own.tx)
	if err != nil {
		return nil, s.copyQueryError(w, e, errcodes.SystemError, err.Error())
	}
	ectx := s.newExecContext()
	ectx.DataDir = s.cfg.DataDir // a COPY … PROGRAM runs in the data directory
	defer ectx.EndJit()
	defer ectx.CloseSubPlans()
	own.ectx = ectx
	ectx.Ctx = stmtCtx
	stmtDone = func() {
		stmtCancel()
		ectx.Ctx = commitCtx
	}
	// COPY FROM is refused on a standby (checkCopyFromReadOnly). M0149-0009a.
	if s.cfg.IsStandby != nil {
		ectx.IsStandby = s.cfg.IsStandby()
	}
	ectx.Catalog = s.sessionCatalog(sess)
	// The free space map and visibility map, as dispatch wires them for
	// every other statement (M0146-0216). Without the FSM, COPY's
	// RelationGetBufferForTuple could neither record a page it left nor find
	// one with room, so it filled the heap strictly forward where PG's COPY
	// returns to earlier pages; without the VM, a COPY into an all-visible
	// page left the page's visibility bit set.
	ectx.Tx = own.tx
	ectx.Session = executor.NewImplicitSession()
	if !own.open {
		sess := connTx.Session()
		ectx.Session = sess
		ectx.SetCmdCounter(sess.CmdCounter())
		ectx.SetComboCIDStore(sess.ComboCIDStore())
		ectx.TxnLockBackendID = connTx.LockBackendID
	} else if prior != nil {
		own.join(ectx, prior)
	}
	ectx.CommandCounterIncrement()
	ectx.CmdID = ectx.GetCurrentCommandId(true)
	ectx.Snap = snap
	own.wireStatementLocks(ectx, lockEpoch)
	// Session identity, exactly as dispatch wires every other statement: the
	// pgstat relation counters (COPY's recordRelInsert staging/pending tiers)
	// are keyed by sessionStatsID(ectx), and pg_stat_force_next_flush() from
	// this connection flushes the SAME id only if the hand-built COPY context
	// carries it. Without this, COPY-loaded counters sat in the id-0 bucket,
	// unreachable by the session's flush and the pg_stat_get_* getters
	// (M-NIGHTLY COPY pgstat loop, same class as the M0119-0006 GetSetting
	// wiring below).
	if sess != nil {
		ectx.AdvisorySessionIdentity = sess
		own.advisoryOwner = sess
	}
	s.wireSyncRep(ectx, sess, w)
	ectx.Activity = s.cfg.Activity // shows what the statement waits for
	if connTx != nil {
		ectx.ProcNum = connTx.ProcNum
	}
	// Thread session identity (M0134-0009 round 2, R5 — the named SELECT/COPY
	// twin): without this, `COPY (SELECT current_user) TO STDOUT` reported the
	// hardcoded/login default instead of the connection's actual SET ROLE /
	// SET SESSION AUTHORIZATION state that plain SELECT already honoured.
	saveSeqState := func() {}
	if connTx != nil {
		connTx.syncRoleTo(ectx)
		ectx.XactCallbacks = connTx.XactCallbacks
		ectx.SessionModules = connTx.Modules
		wireSubxacts(sess, connTx, ectx)
		// Per-connection sequence state, as dispatch wires it for every
		// other statement: a COPY FROM filling an omitted column with
		// `DEFAULT nextval(...)` sets currval/lastval for the session, as in
		// PG (M0146-0054). The map is shared; the lastval scalars are saved
		// back when the COPY ends (deferred below for the synchronous
		// paths, copyInState.onDone for a CopyIn stream).
		saveSeqState = wireSequences(ectx, connTx)
	}
	// Deliver NOTICEs as they are raised (a COPY FROM's trigger RAISE
	// NOTICE included), as dispatch wires every other statement's context;
	// otherwise they sat in ectx.Notices and were never sent (M0146-0055).
	wireNotices(ectx, w)
	defer func() {
		if !streaming {
			saveSeqState()
		}
	}()
	// A standalone `COPY ... TO STDOUT` built its executor context by hand and
	// never attached the session GUC hooks, so it was the one COPY path that
	// could not see `SET datestyle` / `SET timezone` — RunCopyTo's lookups all
	// fell back to the boot defaults and output rendering silently ignored the
	// session. The INLINE COPY path (runInlineCopy) has always had them, since
	// it borrows the batch's ectx; this brings the two into line. M0119-0006.
	if sess != nil {
		ectx.GetSetting = func(name string) (string, bool) {
			_, eff, ok := sess.Get(name)
			return eff, ok
		}
		ectx.SessionLimits = func() *executor.ExecLimits { return sessionLimits(sess) }
		ectx.PlannerSettings = func() optimizer.PlannerSettings { return sessionPlannerSettings(sess) }
		ectx.GetSettingDisplay = func(name string) (string, bool) {
			_, eff, ok := sess.GetDisplay(name)
			return eff, ok
		}
	}
	// Per-database catalog view through wireExtensionRows — the SINGLE site
	// dispatch wires for every other statement (M0110-0003/M0122-0007):
	// CurrentDatabase/CurrentDatabaseOid plus the per-DB
	// pg_extension/pg_class/pg_indexes/pg_tables/pg_constraint/pg_index/
	// pg_attrdef/pg_depend row sources. This is the durable close of the
	// hand-built-context class (third occurrence: M0119-0006 GetSetting,
	// M0134-0009 R5 identity, M0122-0015a database); the sibling audit for
	// this task found every other executor.NewContext site in the package
	// already scoped on purpose (subscription refresh stamps the
	// subscriber's dbOid; the DDL heap-sync guards stamp DefaultDBOid or the
	// created database's oid for shared-catalog work).
	ectx.PlanCatalog = planCat
	if connTx != nil {
		s.wireExtensionRows(ectx, connTx.DBName)
	}

	// fail reports an executor error; finish commits, before CommandComplete so
	// that what a COPY of a DML … RETURNING wrote is visible once the client
	// proceeds, and reports a commit that fails.
	fail := func(err error) (*copyInState, error) {
		return nil, s.copyQueryError(w, e, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
	}
	finish := func(count int64) (*copyInState, error) {
		if err := own.endStatement(); err != nil {
			return fail(err)
		}
		stmtDone()
		if err := own.endCopy(e != nil); err != nil {
			return fail(err)
		}
		if err := w.WriteCommandComplete(fmt.Sprintf("COPY %d", count)); err != nil {
			return nil, err
		}
		return nil, e.readyForQuery(w)
	}
	planNow := func() (optimizer.Node, error) {
		return optimizer.PlanWithSettings(stmts[0], optimizer.WithFdwSession(planCat, ectx), sessionPlannerSettings(sess).WithContext(ectx.Ctx))
	}
	if needsSession {
		node, err = planNow()
	}
	if err == nil {
		node, err = executor.LockPlan(ectx, node, nil, s.snapshotRefresher(ectx), planNow)
	}
	if err != nil {
		if err := askForRefusedData(w, stmts[0], err); err != nil {
			return nil, err
		}
		code, msg := planErrorFields(err)
		return nil, s.copyQueryError(w, e, code, msg, planErrorHintFields(err)...)
	}
	plan = node.(*optimizer.Copy)
	switch plan.Direction {
	case optimizer.CopyTo:
		if plan.Endpoint == optimizer.CopyEndpointFile || plan.Endpoint == optimizer.CopyEndpointProgram {
			// Server-side COPY TO 'file': write file directly, no wire
			// CopyOutResponse/CopyData framing. M0134-0107.
			count, err := executor.RunCopyToFile(ectx, plan)
			if err != nil {
				return fail(err)
			}
			return finish(count)
		}
		count, errorSent, err := s.runCopyToStream(w, ectx, plan, e)
		if err != nil {
			return nil, err
		}
		if errorSent {
			// runCopyToStream already wrote ErrorResponse + RFQ.
			return nil, nil
		}
		return finish(count)
	case optimizer.CopyFrom:
		if plan.Endpoint == optimizer.CopyEndpointFile || plan.Endpoint == optimizer.CopyEndpointProgram {
			// Server-side COPY FROM 'file': read file directly and insert rows.
			count, err := executor.RunCopyFromFile(ectx, plan)
			if err != nil {
				return fail(err)
			}
			return finish(count)
		}
		from, err := executor.NewCopyFromExecutor(ectx, plan)
		if err != nil {
			return fail(err)
		}
		fmtCode := byte(0)
		if executor.IsBinaryFormat(plan.Options) {
			fmtCode = 1
		}
		if err := w.WriteCopyInResponse(fmtCode, nil); err != nil {
			return nil, err
		}
		streaming = true
		return &copyInState{
			extended: e != nil,
			fromExec: from,
			own:      own,
			stmtDone: stmtDone,
			onDone:   func() { stmtDone(); saveSeqState() },
		}, nil
	}
	return nil, s.copyQueryError(w, e, errcodes.FeatureNotSupported, "unknown COPY direction")
}

// runInlineCopy executes a COPY statement that appears inside a
// multi-statement simple-query batch (psql's `\;`-joined commands, which
// libpq delivers as a single Query message with internal ';'). Unlike
// dispatchCopyViaExecutor — which runs the COPY in its own dedicated
// auto-commit transaction and emits its own ReadyForQuery — this runs
// within the batch's shared executor context (ectx, already carrying the
// per-statement transaction and snapshot) and writes only CommandComplete
// on success. The surrounding dispatch loop emits the single trailing
// ReadyForQuery that covers the whole Query message, matching PostgreSQL's
// exec_simple_query semantics (one RFQ per message, one CommandComplete
// per statement).
//
// COPY ... TO STDOUT and server-side COPY ... FROM 'file' are supported
// because neither needs client→server streaming mid-batch. COPY FROM STDIN
// inside a batch is handled by runInlineCopyFromStdin, which reads the
// client's CopyData/CopyDone frames synchronously from r (the connection's
// main read loop is parked until the batch finishes).
//
// On a handled error the relevant write helper has already emitted
// ErrorResponse + ReadyForQuery, so this returns errQueryErrorSent and the
// caller aborts the rest of the batch without emitting a second RFQ.
func (s *Server) runInlineCopy(r *libpq.FrameReader, w *libpq.FrameWriter, ectx *executor.Context, cs *parser.CopyStmt) error {
	if err := executor.CheckCopyServerAccess(ectx, cs); err != nil {
		return s.writeQueryError(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
	}
	// Plan through the batch context's own per-database scoping — the SAME
	// call executeOneSimpleStmt uses (ctxPlanCatalog + ctxPlannerSettings,
	// M0122-0007 slice 4c). The raw s.cfg.Catalog keys relation lookup off
	// DefaultDBOid's namespace, so `COPY t1 TO STDOUT` inside a
	// multi-statement batch raised 42P01 in a CREATE DATABASE–created
	// database even though the standalone path (dispatchCopyViaExecutor,
	// fixed the same loop) and every other statement in the batch resolved
	// it (M0122-0015a Rule-#2 twin: `BEGIN; COPY t1 TO STDOUT; COMMIT`).
	planNow := func() (optimizer.Node, error) {
		return optimizer.PlanWithSettings(cs, ctxPlanCatalog(ectx, s.cfg.Catalog), ctxPlannerSettings(ectx))
	}
	node, perr := planNow()
	if perr == nil {
		node, perr = executor.LockPlan(ectx, node, nil, s.snapshotRefresher(ectx), planNow)
	}
	if perr != nil {
		if err := askForRefusedData(w, cs, perr); err != nil {
			return err
		}
		code, msg := planErrorFields(perr)
		return s.writeQueryError(w, code, msg, planErrorHintFields(perr)...)
	}
	plan, ok := node.(*optimizer.Copy)
	if !ok {
		return s.writeQueryError(w, errcodes.FeatureNotSupported, "expected COPY statement")
	}

	switch plan.Direction {
	case optimizer.CopyTo:
		if plan.Endpoint == optimizer.CopyEndpointFile || plan.Endpoint == optimizer.CopyEndpointProgram {
			// Server-side COPY TO 'file' writes on the server with no wire
			// interaction, so it works inline. M0134-0107.
			count, err := executor.RunCopyToFile(ectx, plan)
			if err != nil {
				return s.writeQueryError(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
			}
			return w.WriteCommandComplete(fmt.Sprintf("COPY %d", count))
		}
		count, errorSent, err := s.runCopyToStream(w, ectx, plan, nil)
		if err != nil {
			// runCopyToStream already wrote ErrorResponse + RFQ on a
			// mid-stream executor error; propagate the sentinel so the
			// batch aborts cleanly.
			return err
		}
		if errorSent {
			return errQueryErrorSent
		}
		return w.WriteCommandComplete(fmt.Sprintf("COPY %d", count))
	case optimizer.CopyFrom:
		if plan.Endpoint == optimizer.CopyEndpointFile || plan.Endpoint == optimizer.CopyEndpointProgram {
			// Server-side COPY FROM 'file' reads on the server with no
			// wire interaction, so it works inline.
			count, err := executor.RunCopyFromFile(ectx, plan)
			if err != nil {
				return s.writeQueryError(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
			}
			return w.WriteCommandComplete(fmt.Sprintf("COPY %d", count))
		}
		return s.runInlineCopyFromStdin(r, w, ectx, plan)
	}
	return s.writeQueryError(w, errcodes.FeatureNotSupported, "unknown COPY direction")
}

// askForRefusedData sends CopyInResponse before the error of a COPY FROM STDIN if
// PostgreSQL does (BeginCopyFrom). Else psql takes the lines of data for statements.
// What the client sends is ignored, as after any COPY that failed.
func askForRefusedData(w *libpq.FrameWriter, stmt parser.Stmt, refused error) error {
	var pe *optimizer.PlanError
	var ee *executor.ExecError
	cs, ok := stmt.(*parser.CopyStmt)
	if !ok || cs.Direction != parser.CopyFrom || cs.Endpoint != parser.CopyEndpointStdin ||
		!(errors.As(refused, &pe) && pe.AfterCopyIn || errors.As(refused, &ee) && ee.AfterCopyIn) {
		return nil
	}
	format := byte(0)
	if executor.IsBinaryFormat(cs.Options) {
		format = 1
	}
	return w.WriteCopyInResponse(format, nil)
}

// runInlineCopyFromStdin drives the CopyInResponse / CopyData* / CopyDone
// handshake for a COPY FROM STDIN that appears inside a multi-statement
// simple-query batch (psql's `\;`-joined commands). It reads the client's
// CopyData/CopyDone/CopyFail frames synchronously from r — the connection's
// main read loop is parked in handleQueryOrCopy until the whole batch
// finishes, so consuming frames here is safe and keeps statement ordering.
//
// Unlike the single-COPY path (copyInState + handleCopyInFrame, driven by the
// main loop), this neither commits nor emits ReadyForQuery: the COPY shares
// the batch's transaction (ectx.Tx), which the dispatch loop commits once at
// the end, and the dispatch loop emits the single trailing RFQ for the whole
// Query message. On success it writes only CommandComplete "COPY n".
//
// A client COPY failure (CopyFail) or a decode/insert error writes
// ErrorResponse + RFQ via writeQueryError and returns errQueryErrorSent so the
// dispatch loop aborts the rest of the batch without a second RFQ. A frame
// read error (or Terminate) returns a non-sentinel error so the connection
// loop tears the connection down.
func (s *Server) runInlineCopyFromStdin(r *libpq.FrameReader, w *libpq.FrameWriter, ectx *executor.Context, plan *optimizer.Copy) error {
	from, err := executor.NewCopyFromExecutor(ectx, plan)
	if err != nil {
		return s.writeQueryError(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
	}
	fmtCode := byte(0)
	if executor.IsBinaryFormat(plan.Options) {
		fmtCode = 1
	}
	if err := w.WriteCopyInResponse(fmtCode, nil); err != nil {
		return err
	}
	// The client only sends CopyData after it has seen CopyInResponse, so the
	// buffered frame must reach the wire before we block on ReadFrame.
	if err := w.Flush(); err != nil {
		return err
	}

	var lineBuf []byte
	for {
		f, err := r.ReadFrame()
		if errors.Is(err, libpq.ErrFrameTooLarge) {
			return s.writeQueryError(w, errcodes.ProtocolViolation, err.Error())
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errCopyInRead, err)
		}
		switch f.Type {
		case libpq.MsgCopyData:
			if from.IsBinary() {
				if _, perr := from.PushBinaryData(f.Payload); perr != nil {
					return s.writeQueryError(w, execErrCode(perr), execErrMsg(perr), execErrDetailFields(perr)...)
				}
				continue
			}
			lineBuf = append(lineBuf, f.Payload...)
			for {
				idx := bytes.IndexByte(lineBuf, '\n')
				if idx < 0 {
					break
				}
				line := lineBuf[:idx]
				// `\.` end-of-data marker (deprecated in v3 but still sent by
				// psql before CopyDone): skip it, matching upstream text COPY.
				// Inside a quoted CSV field it is data, not a marker.
				if !isCopyTextEOD(line) || from.InCsvQuotedField() {
					if perr := from.PushLine(line); perr != nil {
						return s.writeQueryError(w, execErrCode(perr), execErrMsg(perr), execErrDetailFields(perr)...)
					}
				}
				lineBuf = lineBuf[idx+1:]
			}
		case libpq.MsgCopyDone:
			// Flush any partial trailing line (no terminating newline).
			if !from.IsBinary() && len(lineBuf) > 0 && (!isCopyTextEOD(lineBuf) || from.InCsvQuotedField()) {
				if perr := from.PushLine(lineBuf); perr != nil {
					return s.writeQueryError(w, execErrCode(perr), execErrMsg(perr), execErrDetailFields(perr)...)
				}
			}
			if perr := from.Finish(); perr != nil {
				return s.writeQueryError(w, execErrCode(perr), execErrMsg(perr), execErrDetailFields(perr)...)
			}
			return w.WriteCommandComplete(fmt.Sprintf("COPY %d", from.RowsInserted()))
		case libpq.MsgCopyFail:
			msg, merr := extractCString(f.Payload)
			if merr != nil || msg == "" {
				msg = "COPY from stdin aborted by frontend"
			}
			return s.writeQueryError(w, errcodes.QueryCanceled, msg)
		case libpq.MsgFlush:
			// No-op: nothing buffered to push out mid-COPY.
		case libpq.MsgTerminate:
			return fmt.Errorf("%w: %w", errCopyInRead, io.EOF)
		default:
			return s.writeQueryError(w, errcodes.ProtocolViolation,
				fmt.Sprintf("unexpected message %q in COPY FROM STDIN", f.Type))
		}
	}
}

// runCopyToStream drives the CopyOutResponse / CopyData* / CopyDone
// sequence for a CopyTo plan and returns the streamed row count. It
// deliberately stops short of CommandComplete / ReadyForQuery so the
// caller can commit the COPY-internal transaction *before* signalling
// completion — critical for COPY (INSERT/UPDATE/DELETE … RETURNING),
// whose mutations must be durable and visible by the time the client
// is told the command finished. (Streaming a read-only SELECT/table is
// unaffected by the ordering, but COPY(DML) loses visibility otherwise:
// the client races ahead with its next query before the commit lands.)
//
// On a mid-stream executor error this writes the wire ErrorResponse +
// ReadyForQuery itself and returns errorSent=true so the caller rolls
// back and emits nothing further.
func (s *Server) runCopyToStream(w *libpq.FrameWriter, ctx *executor.Context, plan *optimizer.Copy, e *copyExt) (count int64, errorSent bool, err error) {
	// Peek at the options to decide the wire format code before opening
	// the operator — WriteCopyOutResponse must precede any CopyData frames.
	binary := executor.IsBinaryFormat(plan.Options)
	fmtCode := byte(0)
	if binary {
		fmtCode = 1
	}
	if err := w.WriteCopyOutResponse(fmtCode, nil); err != nil {
		return 0, false, err
	}
	// CopyDone goes out before the AFTER ROW triggers of a COPY (DML ...
	// RETURNING) fire, as DoCopyTo's SendCopyEnd precedes EndCopyTo. M0150-0094.
	copyDone := false
	count, _, execErr := executor.RunCopyToEnd(ctx, plan, func(line []byte) error {
		return w.WriteCopyData(line)
	}, func() error {
		copyDone = true
		return w.WriteCopyDone()
	})
	if execErr != nil {
		if wErr := s.copyQueryError(w, e, execErrCode(execErr), execErrMsg(execErr), execErrDetailFields(execErr)...); wErr != nil {
			return count, true, wErr
		}
		return count, true, nil
	}
	if !copyDone {
		if err := w.WriteCopyDone(); err != nil {
			return count, false, err
		}
	}
	// Flush NOTICEs accumulated by DML operators (e.g. trigger RAISE NOTICE). M0097-0140.
	for _, fields := range executorNoticeFrames(ctx) {
		_ = w.WriteNoticeResponse(fields)
	}
	return count, false, nil
}

func (s *Server) handleCopyToStdoutQuery(w *libpq.FrameWriter, matchable string) (*copyInState, error) {
	if !strings.EqualFold(matchable, "COPY (SELECT 1) TO STDOUT") {
		if err := s.writeQueryError(w, errcodes.FeatureNotSupported,
			fmt.Sprintf("COPY TO STDOUT shape not supported by goopg v0: %q", matchable)); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err := w.WriteCopyOutResponse(0, nil); err != nil {
		return nil, err
	}
	if err := w.WriteCopyData([]byte("1\n")); err != nil {
		return nil, err
	}
	if err := w.WriteCopyDone(); err != nil {
		return nil, err
	}
	if err := w.WriteCommandComplete("COPY 1"); err != nil {
		return nil, err
	}
	if err := w.ReadyForQuery(); err != nil {
		return nil, err
	}
	return nil, nil
}

func (s *Server) handleCopyInFrame(w *libpq.FrameWriter, st *copyInState, f libpq.Frame) (bool, error) {
	switch f.Type {
	case libpq.MsgCopyData:
		if st.fromExec == nil {
			st.consumeTextCopyData(f.Payload)
			return false, nil
		}
		if st.fromExec.IsBinary() {
			if _, err := st.fromExec.PushBinaryData(f.Payload); err != nil {
				return true, st.fail(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
			}
			return false, nil
		}
		if err := st.consumeExecCopyData(f.Payload); err != nil {
			return true, st.fail(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
		}
		return false, nil
	case libpq.MsgCopyDone:
		if st.fromExec == nil {
			if st.partialRow {
				st.rows++
				st.partialRow = false
			}
			return true, st.complete(w, st.rows)
		}
		// Flush any partial trailing line (no terminating \n on the wire).
		if len(st.lineBuf) > 0 {
			if err := st.fromExec.PushLine(st.lineBuf); err != nil {
				return true, st.fail(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
			}
			st.lineBuf = st.lineBuf[:0]
		}
		// End-of-stream conditions the per-line path cannot see —
		// today a CSV record left inside a quoted field.
		if err := st.fromExec.Finish(); err != nil {
			return true, st.fail(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
		}
		return true, st.complete(w, st.fromExec.RowsInserted())
	case libpq.MsgCopyFail:
		msg, err := extractCString(f.Payload)
		if err != nil || msg == "" {
			msg = "COPY from stdin aborted by frontend"
		}
		return true, st.fail(w, errcodes.QueryCanceled, msg)
	case libpq.MsgFlush, libpq.MsgSync:
		// CopyGetData ignores Flush and Sync "for the convenience of client
		// libraries (such as libpq) that may send those without noticing
		// that the command they just sent was COPY". M0095-0004c4.
		return false, nil
	case libpq.MsgTerminate:
		st.abort()
		return true, nil
	default:
		// CopyGetData raises "unexpected message type" after reading the
		// type byte, inside a message read, so error recovery turns it into
		// FATAL "terminating connection because protocol synchronization was
		// lost" and the backend exits (postgres.c PostgresMain,
		// pq_is_reading_msg). Both protocols. M0095-0004c4.
		msg := fmt.Sprintf("unexpected message type 0x%02X during COPY from stdin", byte(f.Type))
		s.cfg.Logger.Error(msg)
		if err := st.writeError(w, errcodes.ProtocolViolation, msg); err != nil {
			return true, err
		}
		const fatal = "terminating connection because protocol synchronization was lost"
		s.cfg.Logger.Log(context.Background(), xlog.LogLevelFatal, fatal)
		s.writeFatal(w, errcodes.ProtocolViolation, fatal)
		return true, errCopyProtocolSyncLost
	}
}

// complete ends a COPY FROM STDIN whose data has all arrived: it commits, then
// reports the row count, or reports the commit's failure.
func (st *copyInState) complete(w *libpq.FrameWriter, rows int64) error {
	if st.own != nil {
		if err := st.own.endStatement(); err != nil {
			return st.fail(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
		}
		st.stmtDone()
		if err := st.own.endCopy(st.extended); err != nil {
			return st.fail(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
		}
	}
	if err := w.WriteCommandComplete(fmt.Sprintf("COPY %d", rows)); err != nil {
		return err
	}
	st.succeeded()
	return st.readyForQuery(w)
}

// fail reports an error of a COPY FROM STDIN and aborts its transaction.
func (st *copyInState) fail(w *libpq.FrameWriter, code errcodes.Code, msg string, extra ...libpq.ErrorField) error {
	st.fromExec = nil
	if err := st.writeError(w, code, msg, extra...); err != nil {
		return err
	}
	return st.readyForQueryAfterError(w)
}

func (st *copyInState) writeError(w *libpq.FrameWriter, code errcodes.Code, msg string, extra ...libpq.ErrorField) error {
	err := w.WriteErrorResponse(append([]libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "ERROR"},
		{Code: libpq.FieldSeverityNonLocal, Value: "ERROR"},
		{Code: libpq.FieldSQLState, Value: string(code)},
		{Code: libpq.FieldMessage, Value: msg},
		{Code: libpq.FieldRoutine, Value: "postmaster.handleCopyInFrame"},
	}, extra...))
	st.abort() // the connection's writer has already done it
	return err
}

// abort rolls the COPY's transaction back unless it has ended.
func (st *copyInState) abort() {
	if st.own != nil {
		st.own.abort()
	}
}

// consumeExecCopyData appends chunk into st.lineBuf and pushes every
// completed line through the executor. Returns the first push error
// encountered.
func (st *copyInState) consumeExecCopyData(chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	st.lineBuf = append(st.lineBuf, chunk...)
	for {
		idx := bytes.IndexByte(st.lineBuf, '\n')
		if idx < 0 {
			return nil
		}
		line := st.lineBuf[:idx]
		// libpq's PQputline / PQputCopyData callers (notably
		// pgbench) terminate the data stream with a `\.` line
		// before issuing CopyDone. Upstream's text-mode COPY treats
		// it as an end-of-data marker and drops it; protocol v3
		// uses CopyDone for the actual signal but the literal `\.`
		// frame still arrives. Match upstream's behaviour and
		// silently skip it.
		// Inside a quoted CSV field `\.` is data, not an end-of-data
		// marker (upstream swallows it into the field and then reports
		// `unterminated CSV quoted field`).
		if isCopyTextEOD(line) && !st.fromExec.InCsvQuotedField() {
			st.lineBuf = st.lineBuf[idx+1:]
			continue
		}
		if err := st.fromExec.PushLine(line); err != nil {
			st.lineBuf = st.lineBuf[:0]
			return err
		}
		st.lineBuf = st.lineBuf[idx+1:]
	}
}

// isCopyTextEOD reports whether a single decoded COPY-text line is
// the deprecated `\.` end-of-data marker. The line passed in has
// already had its trailing `\n` stripped; we also tolerate `\r`
// before the `\.` for CRLF clients.
func isCopyTextEOD(line []byte) bool {
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return len(line) == 2 && line[0] == '\\' && line[1] == '.'
}

func (st *copyInState) consumeTextCopyData(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	for _, b := range chunk {
		if b == '\n' {
			st.rows++
		}
	}
	st.partialRow = chunk[len(chunk)-1] != '\n'
}

// syntaxErrorCode returns the SQLSTATE the wire layer should report for a
// parser error: 42601 unless the *parser.SyntaxError carries an explicit
// override. PG's grammar raises a few errors from inside a production with a
// non-syntax code (opt_float's precision checks are 22023), and those set
// SyntaxError.Code so goopg reports the same one.
func syntaxErrorCode(err error) errcodes.Code {
	var se *parser.SyntaxError
	if errors.As(err, &se) && se.Code != "" {
		return errcodes.Code(se.Code)
	}
	return errcodes.SyntaxError
}

// syntaxErrorMsg returns the human-readable message and optional extra
// ErrorFields for a parser error. When err is *parser.SyntaxError it strips
// the internal "(byte N)" suffix and returns a FieldPosition field carrying
// the 1-based byte offset so psql can render the caret-pointer line.
func syntaxErrorMsg(err error) (msg string, extra []libpq.ErrorField) {
	var se *parser.SyntaxError
	if errors.As(err, &se) {
		msg = se.Error()
		if idx := strings.LastIndex(msg, " (byte "); idx >= 0 {
			msg = msg[:idx]
		}
		if se.Pos >= 0 {
			extra = append(extra, libpq.ErrorField{Code: libpq.FieldPosition, Value: strconv.Itoa(se.Pos + 1)})
		}
		if se.Hint != "" {
			extra = append(extra, libpq.ErrorField{Code: libpq.FieldHint, Value: se.Hint})
		}
		return msg, extra
	}
	return err.Error(), nil
}

// planErrorFields extracts the SQLSTATE + message from a planner
// error. Falls back to FeatureNotSupported when the error isn't a
// *PlanError.
func planErrorFields(err error) (errcodes.Code, string) {
	var pe *optimizer.PlanError
	if errors.As(err, &pe) {
		return errcodes.Code(pe.Code), pe.Message
	}
	var ee *executor.ExecError // a foreign-data wrapper's callback
	if errors.As(err, &ee) {
		return execErrCode(ee), execErrMsg(ee)
	}
	return errcodes.FeatureNotSupported, err.Error()
}

// planErrorHintFields returns extra ErrorField(s) for any hint carried
// by the error. Returns nil when no hint is present. M0097-0003.
func planErrorHintFields(err error) []libpq.ErrorField {
	var pe *optimizer.PlanError
	if !errors.As(err, &pe) {
		var ee *executor.ExecError
		if errors.As(err, &ee) {
			return execErrDetailFields(ee)
		}
		return nil
	}
	var fields []libpq.ErrorField
	if pe.Detail != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldDetail, Value: pe.Detail})
	}
	if pe.Hint != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldHint, Value: pe.Hint})
	}
	if pe.Context != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldWhere, Value: pe.Context})
	}
	// PlanError.Pos is 0-based (0 = unset); wire protocol FieldPosition is 1-based.
	if pe.Pos > 0 {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldPosition, Value: strconv.Itoa(pe.Pos + 1)})
	}
	return fields
}

func execErrCode(err error) errcodes.Code {
	var ee *executor.ExecError
	if errors.As(err, &ee) && ee.Code != "" {
		return errcodes.Code(ee.Code)
	}
	return errcodes.SystemError
}

// execErrDetailFields returns extra ErrorField(s) for any Detail, Hint, Context,
// and FieldPosition carried by the error. M0097-0003, M0129-S10.
func execErrDetailFields(err error) []libpq.ErrorField {
	var ee *executor.ExecError
	if !errors.As(err, &ee) {
		return nil
	}
	var fields []libpq.ErrorField
	if ee.Detail != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldDetail, Value: ee.Detail})
	}
	if ee.Hint != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldHint, Value: ee.Hint})
	}
	if ee.Context != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldWhere, Value: ee.Context})
	}
	// ExecError.Pos is 0-based (0 = unset); wire protocol FieldPosition is 1-based.
	if ee.Pos > 0 {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldPosition, Value: strconv.Itoa(ee.Pos + 1)})
	}
	if ee.InternalQuery != "" {
		if ee.InternalPos > 0 || ee.AtStart {
			fields = append(fields, libpq.ErrorField{Code: libpq.FieldInternalPosition, Value: strconv.Itoa(ee.InternalPos + 1)})
		}
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldInternalQuery, Value: ee.InternalQuery})
	}
	return append(fields, errorObjectFields(ee.ErrorObject)...)
}

// errorObjectFields are the fields s, t, c, d and n, as far as they are set.
func errorObjectFields(o executor.ErrorObject) []libpq.ErrorField {
	var fields []libpq.ErrorField
	for _, f := range []libpq.ErrorField{
		{Code: libpq.FieldSchema, Value: o.Schema},
		{Code: libpq.FieldTable, Value: o.Table},
		{Code: libpq.FieldColumn, Value: o.Column},
		{Code: libpq.FieldDataType, Value: o.DataType},
		{Code: libpq.FieldConstraint, Value: o.Constraint},
	} {
		if f.Value != "" {
			fields = append(fields, f)
		}
	}
	return fields
}

func execErrCodeStr(err error) string { return string(execErrCode(err)) }

func execErrMsg(err error) string {
	var ee *executor.ExecError
	if errors.As(err, &ee) {
		return ee.Message
	}
	return err.Error()
}

// newExtendedQueryError builds an extendedQueryError from an executor error,
// extracting Code, Message, Detail, and Position (0-based → 1-based). M0129-S10.
func newExtendedQueryError(err error) *extendedQueryError {
	var ee *executor.ExecError
	if errors.As(err, &ee) {
		pos := 0
		if ee.Pos > 0 {
			pos = ee.Pos + 1 // 0-based → 1-based
		}
		return &extendedQueryError{
			Code:     execErrCode(err),
			Message:  execErrMsg(err),
			Detail:   ee.Detail,
			Hint:     ee.Hint,
			Position: pos,
			Context:  ee.Context,
			Object:   ee.ErrorObject,
		}
	}
	return &extendedQueryError{Code: execErrCode(err), Message: execErrMsg(err)}
}

func newPlannerExtendedQueryError(err error) *extendedQueryError {
	var pe *optimizer.PlanError
	if errors.As(err, &pe) {
		pos := 0
		if pe.Pos > 0 {
			pos = pe.Pos + 1 // 0-based → 1-based
		}
		return &extendedQueryError{
			Code:     errcodes.Code(pe.Code),
			Message:  pe.Message,
			Detail:   pe.Detail,
			Hint:     pe.Hint,
			Position: pos,
			Context:  pe.Context,
		}
	}
	var ee *executor.ExecError
	if errors.As(err, &ee) {
		return newExtendedQueryError(ee)
	}
	return &extendedQueryError{Code: errcodes.FeatureNotSupported, Message: err.Error()}
}
