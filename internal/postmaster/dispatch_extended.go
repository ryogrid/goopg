package postmaster

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// executeExtendedQueryViaExecutor is the parser→planner→executor
// path the extended-query protocol takes when the server has storage
// handles wired. Unlike the simple-query path which streams rows
// directly to the wire writer, the extended path materialises rows
// into the portal so multiple Execute(maxRows) batches can drain
// the same portal — that's what `extendedQueryResult` carries.
//
// Bind parameters go through the input function of their type (bindDatums) into
// executor.Context.Params.
func (s *Server) executeExtendedQueryViaExecutor(ctx context.Context, w *libpq.FrameWriter, sess *misc.SessionRegistry, portal *portalState, limit int32, procNum int32, dbName string, connTx *connTxState) (result *extendedQueryResult, _ *extendedQueryError) {
	inPipeline := connTx != nil && connTx.pipeline != nil
	query, plans, params := portal.Statement.Query, &portal.Statement.Plans, portal.Params
	resumed := portal.cur != nil // the statement was planned and started before
	// DROP DATABASE has real parser grammar (a generic no-op DDL absorption,
	// DropCompatStmt) that would otherwise shadow tryHandleDatabaseDDL's real
	// catalog-backed DROP entirely — see dispatchSimpleQueryViaExecutor's
	// identical pre-parse check (dispatch.go) for the full explanation.
	if kind, _ := classifyDatabaseDDL(query); kind == databaseDDLDrop {
		if res, qerr, handled := s.tryHandleDatabaseOrRoleDDLExtended(query, dbName, connTx.actingRole(), &ddlCallState{ctx: ctx, lockBackend: connTx.LockBackendID, session: connTx.SessionUser, inBlock: sess.InTransactionBlock(), checks: sessionSettingChecks(sess)}, sess); handled {
			return res, qerr
		}
	}
	// M0132-S13: look up the cross-session plan cache BEFORE parsing. The parse
	// (and with it the syntax-error DDL/noop bypass, the empty/multi-statement
	// checks, and the LISTEN/NOTIFY/UNLISTEN intercept) runs only on a cache
	// miss — none of those statement families is ever cacheable (see
	// planCacheIsCacheable, and notifyStmtTag returns before s.pc.Put), so a
	// cache hit implies the query already parsed as exactly one non-notify
	// statement. This removes the per-Execute parser.Parse that was the -N hot
	// path (S11's O-XP-1 profile: 6.2% cum).
	connDBOid := resolveConnDBOid(s.cfg.Catalog, dbName)
	// B-18 commit 1: the fingerprint keys the cache by planner context, so
	// sessions with their own SETs share the cache under their own entry
	// instead of bypassing it. Hoisted: Get and Put below must use the
	// identical key.
	declared := boundParamTypes(params)
	cacheable := s.pc != nil && !isTransactionOrCursorKeyword(leadingKeyword(query))
	cacheKey := ""
	if cacheable {
		cacheKey = planCacheKey(query, connDBOid, s.extendedFingerprint(sess, declared))
	}
	var node optimizer.Node
	var rels []optimizer.PlanRelation // of a cached plan
	// Without parameters there is one plan. Otherwise plans chooses, for which it
	// needs the values, except if they do not matter.
	mode := ""
	if len(params) > 0 {
		mode = planCacheMode(sess)
	}
	lockEpoch := executor.ExclusiveLockEpoch()
	var stmt parser.Stmt // nil on a cache hit
	// Whether this Execute's statement takes a snapshot (stmtRequiresSnapshot).
	// A cache hit is always a planned query or DML. M0095-0004i12.
	takesSnapshot := true
	if !resumed && cacheable && !sessionTempInheritanceActive(s.cfg.Catalog) && !partitionDetachPending(s.cfg.Catalog) && !inheritanceChangePending(s.cfg.Catalog) {
		if e, ok := s.pc.lookup(cacheKey); ok && (len(params) == 0 || e.valueFree && mode != "force_custom_plan") {
			node, rels = e.node, e.rels
			if len(params) > 0 {
				plans.genericPlans++
			}
		}
	}
	if node == nil && !resumed {
		stmts, err := plans.parse(query)
		if err != nil {
			// CREATE/DROP/ALTER DATABASE and CREATE/DROP/ALTER ROLE are not
			// parser grammar (same string-prefix wire-dispatch bypass the
			// simple-query path uses in dispatchSimpleQueryViaExecutor) — try
			// that bypass here too before surfacing a syntax error. M0119-0004.
			if res, qerr, handled := s.tryHandleDatabaseOrRoleDDLExtended(query, dbName, connTx.actingRole(), &ddlCallState{ctx: ctx, lockBackend: connTx.LockBackendID, session: connTx.SessionUser, inBlock: sess.InTransactionBlock(), checks: sessionSettingChecks(sess)}, sess); handled {
				return res, qerr
			}
			if res, qerr, handled := s.tryCompatNoopExtended(query, connTx.DBName, connTx.actingRole(), connTx.SessionUser); handled {
				return res, qerr
			}
			msg, extra := syntaxErrorMsg(err)
			qerr := &extendedQueryError{Code: syntaxErrorCode(err), Message: msg}
			for _, f := range extra {
				switch f.Code {
				case libpq.FieldPosition:
					if p, _ := strconv.Atoi(f.Value); p > 0 {
						qerr.Position = p
					}
				case libpq.FieldHint:
					qerr.Hint = f.Value
				}
			}
			return nil, qerr
		}
		// Per-statement query logging (GOOPG_LOG_STATEMENT), extended protocol.
		// Logged at Execute (the portal's source query) rather than Bind, so a
		// reused portal is not logged per-batch — mirroring PostgreSQL's
		// log_statement on the extended path. No-op when disabled. root-0023.
		stmtStart := time.Now()
		wasLogged := s.logStatement("extended", query, sess, connTx)
		// `log_min_duration_statement` (check_log_duration, postgres.c): timed
		// across every return path below via defer. root-0023 follow-up.
		defer s.logDuration(stmtStart, wasLogged, "extended", query, sess, connTx)
		if len(stmts) == 0 {
			return &extendedQueryResult{Empty: true}, nil
		}
		if len(stmts) > 1 {
			return nil, &extendedQueryError{Code: errcodes.SyntaxError, Message: "extended query may contain only one statement"}
		}
		stmt = stmts[0]
		takesSnapshot = executor.StmtRequiresSnapshot(stmt)
		// LISTEN / NOTIFY / UNLISTEN are handled at the server layer (the planner
		// has no node for them). The simple path intercepts them before planning
		// (dispatch.go:2671); the extended path must too, or they fail at
		// planner.go:289 "unsupported statement type %T". M0132-S12.
		if tag, handled := s.notifyStmtTag(stmt, connTx); handled {
			// NOTIFY buffers into connTx and publishes at the transaction's commit,
			// outside of a block at Sync. LISTEN/UNLISTEN are immediate regardless.
			return &extendedQueryResult{CommandTag: tag}, nil
		}
	} else {
		// Cache hit, or the next rows of an open portal: the query was parsed and
		// planned before. Log the statement exactly as the miss path does, then
		// fall through to the executor.
		stmtStart := time.Now()
		wasLogged := s.logStatement("extended", query, sess, connTx)
		defer s.logDuration(stmtStart, wasLogged, "extended", query, sess, connTx)
	}

	// The transaction starts before planning, which may already need it (an FDW
	// can ask the remote server for estimates).
	//
	// M0132-S3: an Execute that arrives inside an explicit block joins the
	// block's transaction (connTx.Tx(), the accessor — it returns the session's
	// current transaction once an XID has been materialised, M0100-0002, so a
	// statement self-sees the block's earlier writes) instead of beginning and
	// committing one of its own. Mirrors dispatch.go's identical branch.
	inBlock := connTx != nil && connTx.InExplicit()
	own := &ownXact{s: s, connTx: connTx, sess: sess, slot: []int32{procNum}}
	var prior *executor.Context // of the statement before in the pipeline
	if inBlock {
		own.tx = connTx.Tx()
	} else if inPipeline {
		own, prior = connTx.takePipeline()
	} else {
		// Out of block: this Execute owns its transaction, which lives on the
		// connection's OWN ProcArray slot — exactly as the simple path does
		// (dispatch.go). The connection holds that slot exclusively for its
		// lifetime (connHeld), and out of block nothing else uses it, so the
		// historical `(procNum + halfSize) % ConnSlotCount` offset was both
		// unnecessary and unsafe: it deterministically landed the transaction
		// on a DIFFERENT connection's slot, where `Begin` unconditionally
		// clobbers whatever is there, producing `mvcc: unknown transaction`
		// aborts (doc 09 §5 I3). M0132-S7.
		if err := own.begin(); err != nil {
			return nil, &extendedQueryError{Code: errcodes.SystemError, Message: err.Error()}
		}
	}
	if own.open {
		// The GUC side of this Execute's own transaction (see dispatch.go):
		// set_config(..., true) values end with it, an abort undoes its plain
		// SETs. An Execute is never an implicit block.
		sess.BeginImplicitTransaction(false)
	}
	defer func() {
		// Only a transaction this Execute began is finalised here; a block's
		// transaction outlives the Execute and is finalised by its COMMIT /
		// ROLLBACK (or by connection teardown).
		if own.open {
			if result == nil {
				own.abortUnlessReported()
			}
			return
		}
		sess.EndImplicitTransaction(true)
	}()
	stmtCtx, commitCtx, stmtCancel := statementContext(ctx, sess)
	defer stmtCancel()
	// foreignPlanCat is set if planning has to wait for ectx.
	var foreignPlanCat catalog.Catalog
	if stmt != nil {
		// DISCARD ALL's session-layer half, as on the simple path (dispatch.go).
		if ds, ok := stmt.(*parser.DiscardStmt); ok && ds.Mode == "ALL" {
			s.discardAllSessionState(connTx, nil)
		}
	}
	cursor := isCursorStmt(stmt) && connTx != nil
	choose := stmt != nil && !cursor && len(params) > 0
	if stmt != nil && !cursor && !choose {
		var perr error
		planCat := withParamTypes(withTempAccessHook(sessionPlanCatalog(sess, s.cfg.Catalog, connDBOid), connTx), declared)
		if spc, ok := planCat.(*catalog.SearchPathCatalog); ok && s.cfg.TxnMgr != nil {
			spc.TransactionXmin = func() storage.TransactionID {
				if own.open {
					return s.cfg.TxnMgr.TransactionXmin(own.tx)
				}
				return s.cfg.TxnMgr.TransactionXmin(connTx.Tx())
			}
		}
		node, perr = optimizer.PlanWithSettings(stmt, planCat, sessionPlannerSettings(sess).WithContext(stmtCtx))
		if errors.Is(perr, optimizer.ErrFdwSessionRequired) || perr == nil && optimizer.PlanIsPrivate(node) {
			node, foreignPlanCat = nil, planCat
		} else if perr != nil {
			return nil, newPlannerExtendedQueryError(perr)
		} else if cacheable && planCacheIsCacheable(node) {
			s.pc.Put(cacheKey, node, lockEpoch)
		}
	}

	// M0132-S2: BEGIN/COMMIT/ROLLBACK are no longer answered with a bare
	// command tag. They drive the SAME state machine the simple path drives
	// (applyTransactionVerb, txn_verb.go) — but only once the executor context
	// below exists, because the machine needs ctx.Tx, ctx.Session, the
	// Begin/EndLocalTransaction hooks and the pending type-DDL queues.
	txNode, isTxVerb := node.(*optimizer.Transaction)

	// P6: wrap AFTER the plan-cache read/write above, so the cache holds the
	// SERIAL plan and the Gather is chosen per statement from this session's
	// GUCs. See applyParallelPostPass in dispatch.go for why the placement
	// matters.
	//
	// Note this path reads the GUCs from `sess` directly rather than from an
	// executor context: on the extended protocol, planning happens ~40 lines
	// before ectx exists.
	addGather := func(node optimizer.Node) optimizer.Node {
		return optimizer.MaybeAddGather(node, optimizer.ParallelSettings{
			MaxWorkersPerGather: sessionMaxParallelWorkersPerGather(sess),
			MinTableScanBlocks:  sessionMinParallelTableScanSize(sess),
			LeaderParticipates:  sessionParallelLeaderParticipation(sess),
			DebugParallelQuery:  sessionDebugParallelQuery(sess),
			// The size lookup needs only the pool and catalog, both available on
			// the server here — unlike ectx, which does not exist yet on this path.
			BlocksForTable: parallelBlocksForTableFrom(s.cfg.Pool, s.cfg.Catalog),
			BlocksForIndex: parallelBlocksForIndexFrom(s.cfg.Catalog),
		})
	}
	if !isTxVerb && node != nil {
		node = addGather(node)
	}

	// An RR/SSI transaction pins its snapshot at its first snapshot-taking
	// statement, not at BEGIN (see dispatch.go). M0095-0004i12.
	snap, err := s.statementSnapshot(own.tx, takesSnapshot)
	if err != nil {
		return nil, &extendedQueryError{Code: errcodes.SystemError, Message: err.Error()}
	}

	ectx := s.newExecContext()
	own.ectx = ectx
	// Stage 9 (D4.2): tear down SubPlan rescan handles with the
	// statement's Context (see dispatch.go for rationale).
	defer ectx.CloseSubPlans()
	// A standby runs every statement read-only, whichever protocol carries
	// it (the simple path's twin, dispatch.go). M0149-0009a.
	if s.cfg.IsStandby != nil {
		ectx.IsStandby = s.cfg.IsStandby()
	}
	// M0127-P3.3: the extended protocol's twin of the simple path's
	// per-statement spill-file release (dispatch.go). Extended Execute is
	// one statement, so the dispatch scope IS the statement scope here.
	defer ectx.ReleaseSpillFiles()
	ectx.Ctx = stmtCtx
	wireNotices(ectx, w)
	ectx.QueryText = query
	// What the operators queued goes out before the ErrorResponse too.
	sendQueued := func() {
		for _, fields := range executorNoticeFrames(ectx) {
			_ = w.WriteNoticeResponse(fields)
		}
	}
	defer sendQueued()
	ectx.Catalog = s.sessionCatalog(sess)
	ectx.PubSub = pubSubOf(s.cfg.PubSub, sess)
	s.wireExtensionRows(ectx, dbName) // per-database pg_extension (M0110-0003 gap #7c)
	ectx.Tx = own.tx
	// The connection's ProcArray slot. The simple path sets this from
	// connTx.ProcNum (dispatch.go); the extended path must too, or
	// applyTransactionVerb's `BEGIN ISOLATION LEVEL <level>` re-begin
	// (txn_verb.go) lands the correctly-levelled transaction on slot 0 instead
	// of the connection's own slot — so two concurrent SERIALIZABLE blocks
	// opened over this protocol would collide there. M0132-S6.
	ectx.ProcNum = procNum
	if connTx != nil {
		ectx.XactCallbacks = connTx.XactCallbacks
		ectx.SessionModules = connTx.Modules
	}
	// A CALL or DO outside a block and a pipeline may end the transaction, as on
	// the simple path.
	ectx.IsolationChanged = own.isolationChanged
	if own.open && !sess.InTransactionBlock() {
		ectx.PLpgSQLCommitChain = own.chain
		ectx.CommitBetweenRelations = own.betweenRelations(stmt)
	}
	ectx.Snap = snap
	own.wireStatementLocks(ectx, lockEpoch)
	ectx.Checkpointer = s.cfg.Checkpointer
	if s.cfg.WalSummarizer != nil {
		ectx.WalSummarizerState = s.walSummarizerStatus
	}
	// M0127-P3.3: the simple path has always set this (dispatch.go); the
	// extended path never did, so an extended-protocol query's spill files
	// resolved to os.TempDir() instead of <datadir>/base/pgsql_tmp — the
	// sibling-path divergence class again. DataDir is read-only state here.
	ectx.DataDir = s.cfg.DataDir
	ectx.StatsTarget = sessionStatsTarget(sess)
	ectx.WorkMem = sessionWorkMem(sess)
	ectx.MaxParallelWorkersPerGather = sessionMaxParallelWorkersPerGather(sess)
	ectx.MaxParallelWorkers = sessionMaxParallelWorkers(sess)
	ectx.MinParallelTableScanBlocks = sessionMinParallelTableScanSize(sess)
	ectx.ParallelLeaderParticipation = sessionParallelLeaderParticipation(sess)
	ectx.DebugParallelQuery = sessionDebugParallelQuery(sess)
	if sess != nil {
		ectx.AdvisorySessionIdentity = sess
		ectx.GetSetting = func(name string) (string, bool) {
			_, eff, ok := sess.Get(name)
			return eff, ok
		}
		ectx.PlannerSettings = func() optimizer.PlannerSettings { return sessionPlannerSettings(sess) }
		ectx.GetSettingDisplay = func(name string) (string, bool) {
			_, eff, ok := sess.GetDisplay(name)
			return eff, ok
		}
		ectx.SetSetting = sessionSetSetting(ectx, sess)
		ectx.PushFunctionConfig = sessionPushFunctionConfig(sess)
		ectx.PushSessionRole = func(role string) func() {
			sess.PushRole(role)
			return sess.PopRole
		}
		ectx.CheckSetPrivilege = sess.CheckSetPrivilege
		wireModules(ectx, sess)
		ectx.AllSettings = func() []executor.SettingValue {
			all := sess.All()
			out := make([]executor.SettingValue, 0, len(all))
			for _, kv := range all {
				out = append(out, executor.SettingValue{Name: kv.Name, Value: kv.Value})
			}
			return out
		}
		ectx.AllSettingsDisplay = func() []executor.SettingValue {
			all := sess.AllDisplay()
			out := make([]executor.SettingValue, 0, len(all))
			for _, kv := range all {
				out = append(out, executor.SettingValue{Name: kv.Name, Value: kv.Value})
			}
			return out
		}
		// pg_settings: the session's rows (show_all_settings). M0095-0004b3.
		ectx.SettingsRows = func() [][]string { return sess.PGSettingsRows(catalog.VirtualNull) }
		ectx.ExplainSettings = func() []executor.SettingValue {
			all := sess.ExplainVariables()
			out := make([]executor.SettingValue, 0, len(all))
			for _, kv := range all {
				out = append(out, executor.SettingValue{Name: kv.Name, Value: kv.Value})
			}
			return out
		}
		ectx.ResetSetting = sess.Reset
		ectx.ResetAllSettings = sess.ResetAll
		ectx.AlterSystem = func(name, value string, set, resetAll bool) error {
			return sess.AlterSystem(s.cfg.DataDir, name, value, set, resetAll)
		}
		ectx.ReloadConfig = s.reloadConfig
		ectx.BeginLocalTransaction = sess.BeginTransaction
		ectx.InTransactionBlock = sess.InTransactionBlock
		ectx.EndLocalTransaction = func(committed bool) {
			sess.EndTransaction(committed)
			// Re-sync is_superuser / the executor-context mirror after
			// connTx.End() (called by the caller just before this) restores
			// NonSuperuserRole/SessionUser/SetRoleIsActive from a pending
			// SET LOCAL ROLE / SESSION AUTHORIZATION snapshot
			// (SnapshotLocalRoleIfNeeded). M0119-0004, M0134-0009 round 2 (R1).
			if connTx != nil {
				connTx.syncRoleTo(ectx)
				setIsSuperuserGUC(sess, connTx.NonSuperuserRole == "")
			}
		}
	}
	// M0132-S2/S3: inside an explicit block the statement runs against the
	// block's session, not against a fresh throwaway one — the same wiring
	// dispatch.go performs. Without it an in-block Execute would neither see
	// the block's savepoint/DDL-undo state nor advance the block's command
	// counter, so a second Execute could not see the first one's writes.
	if inBlock {
		if bs := connTx.Session(); bs != nil {
			ectx.Session = bs
			ectx.SetCmdCounter(bs.CmdCounter())
			ectx.SetComboCIDStore(bs.ComboCIDStore())
		}
		ectx.UncommittedEnums = connTx.UncommittedEnums
		// Transaction-scoped lock identity: a LOCK TABLE (or a maintenance
		// lock) taken by an in-block statement must be held for the block,
		// not for the statement. dispatch.go keeps the same invariant.
		ectx.TxnLockBackendID = connTx.LockBackendID
	} else {
		// Out of block: wire a throwaway autocommit session exactly as the
		// simple path does (dispatch.go). Without it transactionOp.Open fails
		// on `ctx.Session == nil`, so a SAVEPOINT / RELEASE / ROLLBACK TO
		// issued with no explicit block reports XX000 "transaction statements
		// require Session in Context" instead of PostgreSQL's 25P01 "SAVEPOINT
		// can only be used in transaction blocks". InExplicitTransaction()
		// stays false on this throwaway, so the executor's own 25P01 guard is
		// what fires. M0132-S10.
		ectx.Session = executor.NewImplicitSession()
	}
	if prior != nil {
		own.join(ectx, prior)
	}
	ectx.CommandCounterIncrement()
	ectx.CmdID = ectx.GetCurrentCommandId(true)
	// Seed the statement session's ON COMMIT {DELETE ROWS|DROP} registrations
	// from the connection's persisted list (sibling of dispatch.go's seeding)
	// so an autocommit CREATE TEMP TABLE ... ON COMMIT ... registration made
	// by an earlier message reaches the explicit COMMIT of a later one.
	// M0134-0072.
	if bs, ok := ectx.Session.(*executor.BasicSession); ok {
		if takesSnapshot {
			bs.NoteSnapshot()
		}
		bs.SetOnCommitActions(connTx.OnCommitActions)
	}
	// Wire session-authorization/role tracking so a SET SESSION AUTHORIZATION
	// or SET ROLE that reaches the executor (rather than the fast-path
	// switch in executeExtendedQuery) still updates connTx.NonSuperuserRole
	// and the reportable is_superuser GUC — same wiring as the simple-query
	// executor path (dispatch.go). M0119-0004: previously unwired entirely,
	// so any such statement here was silently dropped.
	if connTx != nil {
		s.wireSetRole(sess, connTx, ectx)
		wireSubxacts(sess, connTx, ectx)
		defer wireSequences(ectx, connTx)()
		// pg_notify(channel, payload) buffers into the connection's transaction
		// so it publishes to LISTENers at commit, exactly like the NOTIFY
		// statement. Mirrors dispatch.go's identical wiring (the simple path
		// sets this, the extended path did not). M0132-S12.
		ectx.QueueNotify = func(channel, payload string) {
			connTx.bufferNotify(channel, payload, connTx.BackendPID)
		}
		ectx.ListeningChannels = func() []string { return s.notify.Channels(connTx.NotifySession) }
	}
	// Match advisorySessionIDFromContext's preference: the per-connection
	// AdvisorySessionIdentity (SessionRegistry) is the stable advisory owner, so
	// xact-scoped advisory locks release under it at txn end (not the
	// BasicSession, which is nil before the first BEGIN). M0118-0003.
	if ectx.AdvisorySessionIdentity != nil {
		own.advisoryOwner = ectx.AdvisorySessionIdentity
	} else if ectx.Session != nil {
		own.advisoryOwner = ectx.Session
	}
	ectx.Activity = s.cfg.Activity // shows what the statement waits for
	ectx.EnableOpportunisticPrune = sessionOpportunisticPrune(sess)
	ectx.SyncRep = s.cfg.SyncRep
	ectx.SyncCommitMode = sessionSyncCommitMode(sess)
	ectx.AsyncCommit = sessionAsyncCommit(sess)
	if s.applyLauncher != nil {
		ectx.OnSubscriptionChange = s.applyLauncher.Wake
		if s.replHandler != nil && connTx != nil {
			pid := int32(connTx.BackendPID)
			ectx.LogicalSlotChanges = func(slot string, peek, binary bool, options []string, physDBOid, nsDBOid uint32) ([]executor.LogicalSlotChange, error) {
				return s.replHandler.SQLSlotChanges(pid, slot, peek, binary, options, physDBOid, nsDBOid, s.slotAdvanceSegmentHook(connTx.ProcNum, func() context.Context { return ectx.Ctx }))
			}
			ectx.LogicalSlotAdvance = func(slot string, moveto uint64, physDBOid uint32) (uint64, error) {
				return s.replHandler.SQLSlotAdvance(pid, slot, moveto, physDBOid)
			}
		}
		ectx.CreateSubscriptionSlot, ectx.DropSubscriptionSlot, ectx.CheckPublicationsOnPublisher,
			ectx.RefreshSubscriptionOnPublisher = s.subscriptionSlotHooks()
		ectx.CheckPublicationsOriginOnPublisher = s.checkPublicationsOrigin
		ectx.AlterSubscriptionSlot = s.alterSubscriptionSlot
		ectx.StopSubscriptionWorker = s.applyLauncher.StopWorker
	}
	s.wireServerDDL(ectx, sess)
	// ON COMMIT DROP at COMMIT changes the catalog with no DDL statement to
	// trip the per-statement invalidation (sibling of the simple-query wiring
	// in dispatch.go); runOnCommit calls this hook so a plan cached before the
	// commit (referencing the dropped temp relation) is not reused.
	// M0134-0072.
	if s.pc != nil {
		ectx.OnCommitDDL = s.pc.Invalidate
	}
	// Wire pg_cancel_backend(pid) here too (sibling of the simple-query path) so
	// the SQL function works regardless of protocol. Depends only on the
	// process-wide cancel registry, not on per-session Activity. M0118-0008.
	ectx.CancelBackend = func(pid int32) bool {
		if pid <= 0 {
			return false
		}
		return s.cancelReg.cancelByPID(uint32(pid))
	}
	// pg_terminate_backend(pid) sibling of the simple-query path. M0118-0009.
	ectx.TerminateBackend = func(pid int32) bool {
		if pid <= 0 {
			return false
		}
		return s.cancelReg.terminateByPID(uint32(pid))
	}
	ectx.BackendRunning = s.cancelReg.running

	// The input functions depend on the session (DateStyle, search_path).
	datums, qerr := bindDatums(ectx, params)
	if qerr != nil {
		return nil, qerr
	}
	ectx.Params = datums

	if resumed {
		res, err := s.runPortal(stmtCtx, w, ectx, portal, limit)
		if err != nil {
			ectx.NoteStatementFailed()
			return nil, newExtendedQueryError(err)
		}
		if _, err := own.endExecute(); err != nil {
			return nil, newExtendedQueryError(err)
		}
		s.writeBackConnTxState(ectx, connTx)
		return res, nil
	}
	if cursor {
		// PerformCursorOpen plans with the values.
		ectx.PlanCatalog = executor.WithParamValues(ectx, withParamTypes(withTransactionXmin(withTempAccessHook(sessionPlanCatalog(sess, s.cfg.Catalog, connDBOid), connTx), ectx), declared))
		res, err := s.extendedCursorStmt(stmtCtx, w, ectx, connTx, stmt, query, limit)
		if err != nil {
			return nil, newExtendedQueryError(err)
		}
		sendQueued()
		stmtCancel()
		ectx.Ctx = commitCtx
		if _, err := own.endExecute(); err != nil {
			return nil, newExtendedQueryError(err)
		}
		s.writeBackConnTxState(ectx, connTx)
		return res, nil
	}

	// M0132-S2/S4: BEGIN/COMMIT/ROLLBACK run the shared state machine here,
	// with the executor context fully wired. Because it is the SAME function
	// the simple path calls, the extended COMMIT inherits the whole
	// finalisation sequence (deferred FK/UNIQUE/EXCLUDE checks, the SSI
	// pre-commit check, the deferred DROP INDEX / ATTACH PARTITION / INHERIT /
	// DROP TABLE / DROP FUNCTION appliers, enum-DDL undo, the NOTIFY publish)
	// rather than a hand-written re-derivation of it.
	if isTxVerb {
		ectx.Ctx = commitCtx
		// own.open means the same thing it does on the simple path: "this
		// dispatch still owns the transaction". applyTransactionVerb clears it
		// when BEGIN promotes the transaction into the block, which is exactly
		// the signal that the deferred rollback above must not fire.
		if out := s.applyTransactionVerb(ectx, connTx, txNode, &own.open); out.Handled {
			s.writeBackConnTxState(ectx, connTx)
			if out.Err != nil {
				return nil, extendedQueryErrorFromVerb(out.Err)
			}
			if err := own.endOutsideBlock(txNode.Verb); err != nil {
				return nil, newExtendedQueryError(err)
			}
			if own.releaseLocks != nil {
				own.releaseLocks() // BEGIN has taken the transaction
			}
			return &extendedQueryResult{CommandTag: out.Tag, WarnFields: verbWarnFields(out), ended: true}, nil
		}
		// Handled == false: SAVEPOINT / RELEASE / ROLLBACK TO are not owned by
		// the state machine; they fall through to the executor exactly as they
		// do on the simple path (M0097-0023). M0132-S10 ruled this correct:
		// transactionOp's execSavepoint/execRelease/execRollbackTo drive the
		// sub-transaction stack off the block's session (wired above), and the
		// out-of-block case reaches their 25P01 guard via the autocommit
		// throwaway session rather than XX000 "requires Session in Context".
	}

	if foreignPlanCat != nil {
		n, perr := optimizer.PlanWithSettings(stmt, optimizer.WithFdwSession(foreignPlanCat, ectx), sessionPlannerSettings(sess).WithContext(stmtCtx))
		if perr != nil {
			return nil, newPlannerExtendedQueryError(perr)
		}
		node = addGather(n)
	}
	custom := false
	if choose {
		var perr error
		node, rels, custom, perr = s.planExtended(ectx, sess, stmt, query, cacheKey, lockEpoch, mode, plans,
			withParamTypes(withTempAccessHook(sessionPlanCatalog(sess, s.cfg.Catalog, connDBOid), connTx), declared))
		if perr != nil {
			return nil, newPlannerExtendedQueryError(perr)
		}
		node = addGather(node)
	}
	node, err = executor.LockPlan(ectx, node, rels, s.snapshotRefresher(ectx), func() (optimizer.Node, error) {
		if stmt == nil { // the plan came from the cache
			stmts, err := parser.Parse(query)
			if err != nil {
				return nil, err
			}
			stmt = stmts[0]
		}
		cat := withParamTypes(withTransactionXmin(withTempAccessHook(sessionPlanCatalog(sess, s.cfg.Catalog, connDBOid), connTx), ectx), declared)
		if custom {
			cat = executor.WithParamValues(ectx, cat)
		}
		n, err := optimizer.PlanWithSettings(stmt, optimizer.WithFdwSession(cat, ectx), sessionPlannerSettings(sess).WithContext(stmtCtx))
		if err != nil {
			return nil, err
		}
		return addGather(n), nil
	})
	if err != nil {
		return nil, newPlannerExtendedQueryError(err)
	}
	if limit > 0 && connTx != nil && onlyReads(node) {
		err := openPortal(ectx, connTx, portal, node)
		var res *extendedQueryResult
		if err == nil {
			res, err = s.runPortal(stmtCtx, w, ectx, portal, limit)
		}
		if err != nil {
			ectx.NoteStatementFailed()
			return nil, newExtendedQueryError(err)
		}
		if _, err := own.endExecute(); err != nil {
			return nil, newExtendedQueryError(err)
		}
		s.writeBackConnTxState(ectx, connTx)
		return res, nil
	}
	held := ectx.HoldTables()
	defer held.Release()
	defer executor.UseIndexReadSets(ectx, node)()
	op, err := executor.Build(node)
	if err != nil {
		return nil, newExtendedQueryError(err)
	}
	// The Execute's AFTER trigger query level (M0146-0076): its queued
	// AFTER ROW / AFTER STATEMENT events fire once the plan has closed
	// cleanly (AfterTriggerEndQuery); any error exit discards them.
	endAfterTriggers := executor.BeginAfterTriggerQuery(ectx)
	defer func() { _ = endAfterTriggers(false) }()
	executor.BorrowRows(op) // the loop below copies each row before the next
	if err := op.Open(ectx); err != nil {
		ectx.NoteStatementFailed()
		_ = op.Close()
		ectx.CloseSubPlans()
		return nil, newExtendedQueryError(err)
	}

	schema := node.Output()
	res := &extendedQueryResult{}
	// A read-shaped plan reports a non-nil schema; writers (Insert/Update/
	// Delete/DDL/Transaction) report nil. A zero-column read (e.g.
	// `SELECT FROM t`, `SELECT;`) reports a non-nil zero-length schema and
	// MUST still emit one DataRow per source row per PostgreSQL — so gate on
	// `schema != nil`, NOT `len(schema) > 0` (which silently dropped every
	// zero-column row here while the simple-query path emitted them). Mirrors
	// dispatch.go's `if schema != nil` guard.
	if schema != nil {
		res.Fields = make([]libpq.FieldDescription, len(schema))
		for i, sc := range schema {
			res.Fields[i] = wireFieldDescription(s.cfg.Catalog, connDBOid, sc.Name, sc.Type)
			res.Fields[i].TableOID, res.Fields[i].ColumnAttNum = sc.OrigTable, uint16(sc.OrigCol) // resorigtbl / resorigcol (M0149-0001h1a40)
			setWireTypeOverride(&res.Fields[i], sc.WireTypeOID)
		}
	}

	// The rows of a statement that cannot stay open are read now.
	rows := newResultRows(ectx, w, schema, limit > 0 || changesRows(node))
	defer func() {
		if result == nil {
			rows.store.Close()
		}
	}()
	for {
		slot, err := op.Next()
		if err == executor.EOF {
			break
		}
		if err != nil {
			ectx.NoteStatementFailed()
			_ = op.Close()
			ectx.CloseSubPlans()
			return nil, newExtendedQueryError(err)
		}
		if schema != nil {
			if err := rows.put(slot.Row()); err != nil {
				ectx.NoteStatementFailed()
				_ = op.Close()
				ectx.CloseSubPlans()
				return nil, newExtendedQueryError(err)
			}
		}
	}
	if err := op.Close(); err != nil {
		return nil, newExtendedQueryError(err)
	}
	// Before the commit and before the client hears of the end: a subquery can
	// have a remote cursor open.
	ectx.CloseSubPlans()
	if err := endAfterTriggers(true); err != nil {
		return nil, newExtendedQueryError(err)
	}
	sendQueued()
	// End-of-statement drain for DEFERRABLE (but not currently deferred-to-
	// COMMIT) UNIQUE/PK checks queued by this Execute, mirroring the
	// simple-query dispatcher's identical hook (dispatch.go). Extended Execute
	// is one statement regardless of whether it owns its transaction or joins
	// an explicit block, so this must run for BOTH cases — PG's constraint
	// trigger queue fires at end of the SQL statement, not end of transaction.
	// A violation here surfaces as this Execute's own error: its own
	// transaction is still open and is aborted, and an in-block
	// violation is reported to the caller, which marks the block failed
	// exactly like any other in-block statement error (handleExecuteFrame →
	// failExplicitBlock). b4-s1-stmt-end-unique.
	if err := own.endStatement(); err != nil {
		return nil, newExtendedQueryError(err)
	}
	stmtCancel()
	ectx.Ctx = commitCtx
	_, isDDL := node.(*optimizer.DDL)
	own.ddl = own.ddl || isDDL
	if res.ended, err = own.endExecute(); err != nil {
		return nil, newExtendedQueryError(err)
	}
	s.writeBackConnTxState(ectx, connTx)

	res.CommandTag = commandTagFor(node, op, int64(rows.n))
	if res.store = rows.store; res.store == nil {
		res.sent = rows.n
	}
	if res.CommandTag == "" {
		res.CommandTag = "OK"
	}
	// DDL invalidates the cross-session plan cache. M0098-0005.
	if isDDL && s.pc != nil {
		s.pc.Invalidate()
	}
	return res, nil
}

// tryHandleDatabaseOrRoleDDLExtended is the extended-query-protocol
// counterpart of dispatchSimpleQueryViaExecutor's CREATE/DROP/ALTER
// DATABASE and CREATE/DROP/ALTER ROLE wire-dispatch bypass (dispatch.go
// ~line 122-183): goopg's parser has no grammar for these statements at
// all, so both protocols intercept them by string-prefix matching before
// falling through to a syntax error. Until this fix the extended path had
// no such hook, so a client that sends these DDL statements through a
// prepared statement (JDBC, npgsql, psycopg2's default protocol, etc.
// rather than psql's simple-query default) got a silent 42601 syntax
// error instead of the DDL being applied — a real correctness bug, not
// just missing test coverage. M0119-0004-ACLHEAP.
//
// Unlike the simple-query path, a single Parse message may only carry one
// SQL command (wire protocol spec), so the splitLeadingRoleDDL
// multi-statement recursion dispatch.go needs has no counterpart here.
//
// Returns handled=false when query is not a DDL form this bypass
// recognises, so the caller falls through to its normal syntax-error path.
func (s *Server) tryHandleDatabaseOrRoleDDLExtended(query, dbName, actingRole string, st *ddlCallState, sess *misc.SessionRegistry) (*extendedQueryResult, *extendedQueryError, bool) {
	resolveCurrentGUC := currentGUCResolver(func(name string) (string, bool) {
		if sess == nil {
			return "", false
		}
		_, eff, ok := sess.GetDisplay(name)
		return eff, ok
	})
	if handled, notice, herr := s.tryHandleDatabaseDDLWith(st, query, dbName, actingRole, resolveCurrentGUC); handled {
		if herr != nil {
			hint, detail := "", ""
			if de, ok := herr.(*databaseDDLError); ok {
				hint, detail = de.hint, de.detail
			}
			return nil, &extendedQueryError{Code: databaseDDLErrorSQLState(herr), Message: herr.Error(), Hint: hint, Detail: detail}, true
		}
		return &extendedQueryResult{CommandTag: databaseDDLCommandTag(query), Notice: notice, ended: true}, nil, true
	}
	return nil, nil, false
}

// tryCompatNoopExtended is the extended-query-protocol counterpart of
// dispatchSimpleQueryViaExecutor's compatNoopCommandTag absorption
// (dispatch.go ~line 180): GRANT/REVOKE/CREATE SCHEMA/COMMENT ON/SECURITY
// LABEL forms (and a few CREATE/ALTER/DROP ROLE/DATABASE spellings already
// covered by tryHandleDatabaseOrRoleDDLExtended above) that the parser
// doesn't recognise at all. Until this fix a client using Parse/Bind/
// Execute (JDBC/npgsql/psycopg2's default) for one of these forms got a
// hard 42601 syntax error instead of the same no-op absorption psql's
// simple-query default receives — a real correctness gap, not just missing
// coverage. M0119-0004-ACLHEAP follow-up (loop #86, item (3) of the loop
// #84 row, `0119-0004cv`/`0119-0004cw`).
//
// Returns handled=false when query does not match any compatNoopCommandTag
// prefix, so the caller falls through to its normal syntax-error path.
func (s *Server) tryCompatNoopExtended(query, database, actingRole, sessionUser string) (*extendedQueryResult, *extendedQueryError, bool) {
	tag, ok := compatNoopCommandTag(query)
	if !ok {
		return nil, nil, false
	}
	if tag == "CREATE SCHEMA" {
		if werr := s.registerCompatNoopSchema(query, database, actingRole, sessionUser); werr != nil {
			return nil, &extendedQueryError{Code: compatNoopSchemaErrorCode(werr), Message: werr.Error()}, true
		}
	}
	return &extendedQueryResult{CommandTag: tag}, nil, true
}
