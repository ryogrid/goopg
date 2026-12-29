package postmaster

import (
	"time"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

type extendedState struct {
	statements   map[string]*preparedStatement
	prepared     *preparedStatements // the same and those of PREPARE
	portals      map[string]*portalState
	syncRequired bool
	// pendingCopyIn is a COPY FROM STDIN an Execute just started; the
	// message loop takes it over and feeds it the CopyData that follows.
	// M0095-0004c4.
	pendingCopyIn *copyInState
	ProcNum       int32 // backend's ProcArray slot; forwarded to Begin calls
	DBName       string // connection's database; scopes pg_extension (M0110-0003 gap #7c)
	// ctx ends the message being handled: statement_timeout or a cancel.
	ctx context.Context
	// connTx has the cursors of the portals; nil in tests.
	connTx *connTxState
}

// beginMessage gives a Parse or Describe message, which can plan its query, a
// context that a CancelRequest and statement_timeout end.
func (state *extendedState) beginMessage(ctx context.Context, entry *cancelEntry, sess *misc.SessionRegistry) (end func()) {
	ctx, cancel := context.WithCancel(ctx)
	entry.setQueryCancel(cancel)
	stmtCtx, _, stmtCancel := statementContext(ctx, sess)
	state.ctx = stmtCtx
	return func() {
		entry.clearQueryCancel()
		stmtCancel()
		cancel()
		state.ctx = nil
	}
}

type preparedStatement struct {
	Name       string
	Query      string
	ParamCount int
	// ParamTypes is the input type Bind runs per parameter, $1 first
	// (bindParamTypes). M0095-0004i4d.
	ParamTypes []string
	// DeclaredTypes are the Parse message's type OIDs as planner types
	// (paramTypesFromOIDs), completed by deduceParamTypes. An entry without a
	// name is a parameter whose use gives it no type.
	DeclaredTypes []catalog.Type
	ParamOIDs     []uint32 // what ParameterDescription reports
	NoResult      bool     // returnsNothing; if false it is not known
	Plans         planSource
}

type portalState struct {
	Name      string
	Statement *preparedStatement
	Params    []boundParam
	Result    *extendedQueryResult
	RowPos    int // of the rows that Result has kept
	// cur is the open plan of a SELECT that was not run to its end.
	cur *cursorEntry
}

type boundParam struct {
	IsNull bool
	Text   string
	Type   catalog.Type // preparedStatement.DeclaredTypes; zero when it has none
	// Received says that Bind has converted the value: Datum is what the input or
	// the receive function made of it.
	Received bool
	Datum    executor.Datum
}

type extendedMessageError struct {
	Code     errcodes.Code
	Message  string
	Detail   string // errdetail text; "" = omit FieldDetail
	Hint     string // errhint text; "" = omit FieldHint
	Routine  string
	Position int // 1-based offset; 0 = omit FieldPosition
	// Context is the CONTEXT (W) field: error-context lines, innermost
	// first, one per line. M0095-0004i4a.
	Context string
	Object  executor.ErrorObject
}

type extendedQueryResult struct {
	Fields     []libpq.FieldDescription
	Rows       [][][]byte
	CommandTag string
	Empty      bool
	Notice     string // NoticeResponse text to emit before CommandComplete; "" = none
	// WarnFields is a fully-formed NoticeResponse field set to emit before
	// CommandComplete — the shape PG's "there is no transaction in progress"
	// WARNING needs (severity WARNING + SQLSTATE 25P01), which the plain
	// Notice string above cannot express. M0132-S2.
	WarnFields []libpq.ErrorField
	// store has the rows instead of Rows, cell by cell as text. Or they went to
	// the client: sent of them, and if suspended there may be others.
	store     *executor.RowStore
	sent      int
	suspended bool
	// ended is set if the statement has ended its transaction, or began a block.
	ended bool
}

type extendedQueryError struct {
	Code     errcodes.Code
	Message  string
	Detail   string // errdetail text; "" = omit FieldDetail
	Hint     string // errhint text; "" = omit FieldHint
	Position int    // 1-based offset; 0 = omit FieldPosition
	Context  string // CONTEXT (W) field text; "" = omit. M0095-0004i4a.
	Object   executor.ErrorObject
}

func newExtendedState() *extendedState {
	return &extendedState{
		statements: map[string]*preparedStatement{},
		portals:    map[string]*portalState{},
	}
}

func (s *Server) writeExtendedMessageError(w *libpq.FrameWriter, em *extendedMessageError) error {
	// As in writeQueryError: a stop's message replaces the error, and the
	// non-nil return closes the connection.
	if err := s.shutdownEndsStatement(w, em.Code); err != nil {
		return err
	}
	routine := em.Routine
	if routine == "" {
		routine = "postmaster.runPostStartupLoop"
	}
	fields := []libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "ERROR"},
		{Code: libpq.FieldSeverityNonLocal, Value: "ERROR"},
		{Code: libpq.FieldSQLState, Value: string(em.Code)},
		{Code: libpq.FieldMessage, Value: em.Message},
		{Code: libpq.FieldRoutine, Value: routine},
	}
	if em.Position > 0 {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldPosition, Value: strconv.Itoa(em.Position)})
	}
	if em.Detail != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldDetail, Value: em.Detail})
	}
	if em.Hint != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldHint, Value: em.Hint})
	}
	if em.Context != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldWhere, Value: em.Context})
	}
	fields = append(fields, errorObjectFields(em.Object)...)
	s.logStatementError(em.Code, em.Message, em.Detail, em.Hint, em.Context)
	return w.WriteErrorResponse(fields)
}

func (s *Server) handleParseFrame(state *extendedState, payload []byte, sess *misc.SessionRegistry) (em *extendedMessageError) {
	start := time.Now()
	pr := payloadReader{buf: payload}
	name, err := pr.readCString()
	if err != nil {
		return protoViolation("invalid Parse message: "+err.Error(), "postmaster.handleParseFrame")
	}
	query, err := pr.readCString()
	if err != nil {
		return protoViolation("invalid Parse message: "+err.Error(), "postmaster.handleParseFrame")
	}
	s.noteDebugQuery(query)
	nTypeOIDs, err := pr.readUint16()
	if err != nil {
		return protoViolation("invalid Parse message: "+err.Error(), "postmaster.handleParseFrame")
	}
	declaredOIDs := make([]uint32, 0, nTypeOIDs)
	for i := 0; i < int(nTypeOIDs); i++ {
		oid, err := pr.readUint32()
		if err != nil {
			return protoViolation("invalid Parse message: "+err.Error(), "postmaster.handleParseFrame")
		}
		declaredOIDs = append(declaredOIDs, oid)
	}
	if !pr.done() {
		return protoViolation("invalid Parse message: trailing bytes", "postmaster.handleParseFrame")
	}

	// exec_parse_message runs parse analysis, so a statement that names an
	// unknown column, table or function fails at Parse — before any Describe
	// or Execute — and is not stored (an unnamed one replaces nothing).
	// M0095-0004c1.
	nparams := max(inferParamCount(query), len(declaredOIDs))
	a, em := s.analyzeAtParse(state.ctx, query, sess, state.DBName, paramTypesFromOIDs(s.cfg.Catalog, declaredOIDs), nparams)
	if em != nil {
		em.Position = characterPosition(query, em.Position)
		return em
	}
	// exec_parse_message's check_log_duration line. M0095-0004i4c.
	defer func() {
		if em == nil {
			s.logExtendedDuration(start, "parse", name, "", query, nil, false, sess)
		}
	}()
	stmt := &preparedStatement{Name: name, Query: query, ParamCount: nparams, ParamTypes: make([]string, nparams), DeclaredTypes: a.types,
		ParamOIDs: paramTypeOIDs(declaredOIDs, a.oids, nparams), NoResult: a.noResult, Plans: planSource{tree: a.tree, paramRows: a.paramRows}}
	for n, t := range bindParamTypes(query, declaredOIDs, a.casts) {
		if n >= 1 && n <= nparams {
			stmt.ParamTypes[n-1] = t
		}
	}
	for i, t := range a.types {
		if t.Name != "" && !t.IsArray && stmt.ParamTypes[i] == "" {
			stmt.ParamTypes[i] = executor.BindParamInputType(t.Name)
		}
	}
	if state.prepared.has(name) {
		return &extendedMessageError{Code: errcodes.DuplicatePstatement, Message: fmt.Sprintf("prepared statement %q already exists", name), Routine: "StorePreparedStatement"}
	}
	state.statements[name] = stmt
	return nil
}

// interruptedMessage is the error of a message whose context has ended.
func interruptedMessage(ctx context.Context) *extendedMessageError {
	if ctx == nil || ctx.Err() == nil {
		return nil
	}
	err := executor.StatementCanceled(ctx.Err())
	return &extendedMessageError{Code: execErrCode(err), Message: execErrMsg(err), Routine: "ProcessInterrupts"}
}

// analyzeAtParse is the part of exec_parse_message's parse_analyze that goopg
// can run before Bind: for a query that parses as one SELECT, INSERT, UPDATE,
// DELETE or MERGE, it plans the statement (goopg's analysis happens in the
// planner) and returns a planning failure whose SQLSTATE is in class 42
// (syntax error or access rule violation: undefined column, table, function,
// ambiguous reference, …) as PostgreSQL's Parse would. A statement already in
// the plan cache has been analysed and is not planned again. Anything else —
// statements the parser does not take (the string-prefix fast paths handle
// some of them), utility statements, other planning failures — is left to
// Execute, as before.
func (s *Server) analyzeAtParse(ctx context.Context, query string, sess *misc.SessionRegistry, dbName string, declared []catalog.Type, nparams int) (a analyzedStmt, em *extendedMessageError) {
	a.types = declared
	if !s.cfg.hasStorage() {
		return a, nil
	}
	if strings.TrimSpace(query) == "" {
		return a, nil
	}
	if kw := leadingKeyword(query); kw != "DECLARE" && kw != "PREPARE" && isTransactionOrCursorKeyword(kw) {
		return a, nil // nothing to analyze
	}
	connDBOid := resolveConnDBOid(s.cfg.Catalog, dbName)
	open := openParams(declared, nparams)
	cacheable := s.pc != nil && !sessionTempInheritanceActive(s.cfg.Catalog) && !partitionDetachPending(s.cfg.Catalog) && !inheritanceChangePending(s.cfg.Catalog)
	paramKey := ""
	if open && s.pc != nil {
		paramKey = planCacheKey(query, connDBOid, s.extendedFingerprint(sess, declared))
		if known, ok := s.pc.params.get(paramKey); ok {
			a, open = known, false
			if cacheable { // it has been analysed, and no DDL ran since
				return a, nil
			}
		}
	}
	if cacheable && !open {
		cacheFP := s.extendedFingerprint(sess, a.types)
		if _, _, ok := s.pc.Get(planCacheKey(query, connDBOid, cacheFP)); ok {
			return a, nil
		}
	}
	stmts, err := parser.Parse(query)
	if err != nil {
		// exec_parse_message's raw_parser: a syntax error fails the Parse, and
		// the statement is not stored, so a later Bind/Execute of it reports
		// "prepared statement ... does not exist". Only for statements that
		// begin like a query or DML: goopg handles some other statements
		// (CREATE/DROP DATABASE and ROLE, compatibility no-ops) by string
		// match before its grammar, and those must still reach Execute.
		// M0095-0004i6.
		switch leadingKeyword(query) {
		case "SELECT", "INSERT", "UPDATE", "DELETE", "WITH", "VALUES", "TABLE", "MERGE":
			msg, extra := syntaxErrorMsg(err)
			em := &extendedMessageError{Code: syntaxErrorCode(err), Message: msg, Routine: "postmaster.handleParseFrame"}
			for _, f := range extra {
				switch f.Code {
				case libpq.FieldPosition:
					if p, _ := strconv.Atoi(f.Value); p > 0 {
						em.Position = p
					}
				case libpq.FieldHint:
					em.Hint = f.Value
				}
			}
			return analyzedStmt{}, em
		}
		return a, nil
	}
	if len(stmts) != 1 {
		return a, nil
	}
	a.casts = castParamTypes(stmts[0], query)
	planCat := sessionPlanCatalog(sess, s.cfg.Catalog, connDBOid)
	query1 := analyzableStmt(stmts[0])
	if query1 == nil {
		return a, nil
	}
	a.noResult = returnsNothing(stmts[0])
	var perr error
	if open {
		settings := sessionPlannerSettings(sess).WithContext(ctx)
		if first, ok := firstRowOnly(query1); ok {
			if a.types, a.oids, perr = deduceParamTypes(first, planCat, connDBOid, declared, nparams, settings); perr == nil {
				rowParamTypes(query1.(*parser.InsertStmt), a.types, a.oids)
				if query1 == stmts[0] {
					a.tree, a.paramRows = query1, true
				}
			}
		} else {
			a.types, a.oids, perr = deduceParamTypes(query1, planCat, connDBOid, declared, nparams, settings)
		}
		if perr == nil && paramKey != "" && a.tree == nil { // what has a tree is soon found out again
			s.pc.params.put(paramKey, a)
		}
	} else if query1 == stmts[0] {
		_, perr = planForSchema(query1, withParamTypes(planCat, a.types), sessionPlannerSettings(sess).WithContext(ctx))
	}
	if em := interruptedMessage(ctx); em != nil {
		return analyzedStmt{}, em
	}
	if perr != nil && query1 == stmts[0] {
		var pe *optimizer.PlanError
		if !errors.As(perr, &pe) || !strings.HasPrefix(pe.Code, "42") && !optimizer.IsAnalysisError(pe) {
			return a, nil
		}
		qe := newPlannerExtendedQueryError(perr)
		return analyzedStmt{}, &extendedMessageError{
			Code:     qe.Code,
			Message:  qe.Message,
			Detail:   qe.Detail,
			Hint:     qe.Hint,
			Position: qe.Position,
			Context:  qe.Context,
			Routine:  "postmaster.handleParseFrame",
		}
	}
	// The plan is not cached here: Execute plans through withTempAccessHook,
	// which records temp-namespace access for PREPARE TRANSACTION's check, and
	// a plan cached at Parse would let Execute skip that.
	return a, nil
}

func (s *Server) handleBindFrame(state *extendedState, payload []byte, sess *misc.SessionRegistry) *extendedMessageError {
	start := time.Now()
	pr := payloadReader{buf: payload}
	portalName, err := pr.readCString()
	if err != nil {
		return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
	}
	statementName, err := pr.readCString()
	if err != nil {
		return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
	}
	stmt, ok := state.statements[statementName]
	if !ok {
		return missingPreparedStatement(statementName, "postmaster.handleBindFrame")
	}
	reportRunning(s.cfg.Activity, state.ProcNum, stmt.Query)

	nParamFormats, err := pr.readUint16()
	if err != nil {
		return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
	}
	paramFormats := make([]uint16, 0, nParamFormats)
	for i := 0; i < int(nParamFormats); i++ {
		f, err := pr.readUint16()
		if err != nil {
			return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
		}
		paramFormats = append(paramFormats, f)
	}

	nParams, err := pr.readUint16()
	if err != nil {
		return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
	}
	// Upstream's guard is `numPFormats > 1 && numPFormats != numParams`
	// (postgres.c:1720-1724) — 0 means "all text", 1 means "this code for
	// every parameter". The extra `!= 1` term below is the same predicate
	// spelled out; only the message text is upstream's. M0134-0157.
	if len(paramFormats) != 0 && len(paramFormats) != 1 && len(paramFormats) != int(nParams) {
		return protoViolation(
			fmt.Sprintf("bind message has %d parameter formats but %d parameters", len(paramFormats), nParams),
			"postmaster.handleBindFrame",
		)
	}
	if int(nParams) != stmt.ParamCount {
		return protoViolation(
			fmt.Sprintf("bind message supplies %d parameters, but prepared statement %q requires %d",
				nParams, statementName, stmt.ParamCount),
			"postmaster.handleBindFrame",
		)
	}
	if portalName == "" {
		if err := state.dropPortal(""); err != nil {
			return portalError(err, "postmaster.handleBindFrame")
		}
	} else {
		_, exists := state.portals[portalName]
		if !exists && state.connTx != nil {
			_, exists = state.connTx.cursorLookup(portalName)
		}
		if exists { // CreatePortal
			return &extendedMessageError{Code: "42P03", Message: fmt.Sprintf("cursor \"%s\" already exists", portalName), Routine: "postmaster.handleBindFrame"}
		}
	}
	var inputCtx executor.Context // the input functions run here need no session
	params := make([]boundParam, 0, nParams)
	for i := 0; i < int(nParams); i++ {
		var declared catalog.Type
		if i < len(stmt.DeclaredTypes) {
			declared = stmt.DeclaredTypes[i]
		}
		fmtCode := bindFormatCode(paramFormats, i)
		if fmtCode > 1 {
			return &extendedMessageError{
				Code:    errcodes.InvalidParameterValue,
				Message: fmt.Sprintf("unsupported format code: %d", int16(fmtCode)),
				Routine: "postmaster.handleBindFrame",
			}
		}
		vlen, err := pr.readInt32()
		if err != nil {
			return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
		}
		if vlen < -1 {
			return protoViolation("invalid Bind message: negative parameter length", "postmaster.handleBindFrame")
		}
		if vlen == -1 {
			params = append(params, boundParam{IsNull: true, Type: declared})
			continue
		}
		b, err := pr.readBytes(int(vlen))
		if err != nil {
			return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
		}
		if fmtCode == 1 {
			p, em := s.receiveParam(b, declared, i+1, state.DBName)
			if em != nil {
				return em
			}
			params = append(params, p)
			continue
		}
		params = append(params, boundParam{Text: string(b), Type: declared})
		// exec_bind_message's OidInputFunctionCall: a value its type's input
		// function rejects fails here, at Bind, with
		// bind_param_error_callback's context. M0095-0004i4d.
		if t := stmt.ParamTypes[i]; t != "" {
			d, verr := executor.BindParamInput(&inputCtx, params[i].Text, t)
			if verr == nil && (declared.Name == t || executor.BindParamInputType(declared.Name) == t) && !declared.IsArray && !d.IsNull() {
				params[i].Received, params[i].Datum = true, d
			}
			if verr != nil {
				em := &extendedMessageError{Code: errcodes.InvalidTextRepresentation, Message: verr.Error(), Routine: "postmaster.handleBindFrame"}
				if ee, ok := verr.(*executor.ExecError); ok {
					em.Code, em.Message, em.Detail, em.Hint = errcodes.Code(ee.Code), ee.Message, ee.Detail, ee.Hint
				}
				em.Context = bindParamContext(portalName, i+1, string(b), sessionIntGUC(sess, "log_parameter_max_length_on_error", 0))
				return em
			}
		}
	}

	nResultFormats, err := pr.readUint16()
	if err != nil {
		return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
	}
	resultFormats := make([]uint16, 0, nResultFormats)
	for i := 0; i < int(nResultFormats); i++ {
		f, err := pr.readUint16()
		if err != nil {
			return protoViolation("invalid Bind message: "+err.Error(), "postmaster.handleBindFrame")
		}
		resultFormats = append(resultFormats, f)
	}
	if len(resultFormats) != 0 && len(resultFormats) != 1 {
		return protoViolation("invalid Bind message: result format code count mismatch", "postmaster.handleBindFrame")
	}
	for _, f := range resultFormats {
		if f != 0 {
			return &extendedMessageError{
				Code:    errcodes.FeatureNotSupported,
				Message: "binary result formats are not supported",
				Routine: "postmaster.handleBindFrame",
			}
		}
	}
	if !pr.done() {
		return protoViolation("invalid Bind message: trailing bytes", "postmaster.handleBindFrame")
	}

	state.portals[portalName] = &portalState{
		Name:      portalName,
		Statement: stmt,
		Params:    params,
	}
	// exec_bind_message's check_log_duration line with errdetail_params.
	// M0095-0004i4c.
	s.logExtendedDuration(start, "bind", statementName, portalName, stmt.Query, params, true, sess)
	return nil
}

func (s *Server) handleDescribeFrame(state *extendedState, payload []byte, w *libpq.FrameWriter, sess *misc.SessionRegistry, connTx *connTxState) (*extendedMessageError, error) {
	pr := payloadReader{buf: payload}
	kind, err := pr.readByte()
	if err != nil {
		return protoViolation("invalid Describe message: "+err.Error(), "postmaster.handleDescribeFrame"), nil
	}
	name, err := pr.readCString()
	if err != nil {
		return protoViolation("invalid Describe message: "+err.Error(), "postmaster.handleDescribeFrame"), nil
	}
	if !pr.done() {
		return protoViolation("invalid Describe message: trailing bytes", "postmaster.handleDescribeFrame"), nil
	}

	switch kind {
	case 'S':
		stmt, ok := state.statements[name]
		if !ok {
			return missingPreparedStatement(name, "postmaster.handleDescribeFrame"), nil
		}
		if err := w.WriteParameterDescription(stmt.ParamOIDs); err != nil {
			return nil, err
		}
		fields := s.describeStatement(state, stmt, sess, connTx)
		if em := interruptedMessage(state.ctx); em != nil {
			return em, nil
		}
		// nil = no result set (write/DDL/txn) → NoData; a non-nil but empty
		// slice is a zero-column read (`SELECT FROM t`) → RowDescription with
		// 0 fields, matching PostgreSQL.
		if fields == nil {
			if err := w.WriteNoData(); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if err := w.WriteRowDescription(fields); err != nil {
			return nil, err
		}
		return nil, nil
	case 'P':
		portal, ok := state.portals[name]
		if !ok {
			return &extendedMessageError{
				Code:    errcodes.InvalidCursorName,
				Message: fmt.Sprintf("portal %q does not exist", name),
				Routine: "postmaster.handleDescribeFrame",
			}, nil
		}
		fields := s.describeStatement(state, portal.Statement, sess, connTx)
		if em := interruptedMessage(state.ctx); em != nil {
			return em, nil
		}
		// nil = no result set (write/DDL/txn) → NoData; a non-nil but empty
		// slice is a zero-column read (`SELECT FROM t`) → RowDescription with
		// 0 fields, matching PostgreSQL.
		if fields == nil {
			if err := w.WriteNoData(); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if err := w.WriteRowDescription(fields); err != nil {
			return nil, err
		}
		return nil, nil
	default:
		return protoViolation("invalid Describe message: target must be 'S' or 'P'", "postmaster.handleDescribeFrame"), nil
	}
}

func (s *Server) handleExecuteFrame(ctx context.Context, state *extendedState, payload []byte, w *libpq.FrameWriter, sess *misc.SessionRegistry, connTx *connTxState) (em *extendedMessageError, werr error) {
	start := time.Now()
	pr := payloadReader{buf: payload}
	portalName, err := pr.readCString()
	if err != nil {
		return protoViolation("invalid Execute message: "+err.Error(), "postmaster.handleExecuteFrame"), nil
	}
	maxRows, err := pr.readInt32()
	if err != nil {
		return protoViolation("invalid Execute message: "+err.Error(), "postmaster.handleExecuteFrame"), nil
	}
	if !pr.done() {
		return protoViolation("invalid Execute message: trailing bytes", "postmaster.handleExecuteFrame"), nil
	}

	portal, ok := state.portals[portalName]
	if ok {
		if portal.Statement != nil {
			reportRunning(s.cfg.Activity, state.ProcNum, portal.Statement.Query)
		}
		// exec_execute_message's check_log_duration line with
		// errdetail_params, for a statement that completed. M0095-0004i4c.
		defer func() {
			if em == nil && werr == nil && portal.Statement != nil {
				s.logExtendedDuration(start, "execute", portal.Statement.Name, portalName, portal.Statement.Query, portal.Params, true, sess)
				// exec_execute_message: a completed statement whose transaction
				// goes on leaves XACT_FLAGS_PIPELINING set, so what follows
				// before Sync runs in the pipeline's implicit transaction
				// block. M0095-0004i5a.
				goesOn := connTx.pipeline != nil || portal.Result == nil || !portal.Result.ended
				sess.SetPipelining(goesOn)
				if !goesOn {
					state.endPortals()
				}
			}
		}()
	}
	if !ok {
		return noPortal(portalName), nil
	}
	if portal.cur != nil && portal.cur.closed {
		if connTx.IsFailed() { // the error closed its plan, the portal stays until ROLLBACK
			return &extendedMessageError{Code: "25P02", Message: abortedBlockMessage, Routine: "postmaster.handleExecuteFrame"}, nil
		}
		_ = state.dropPortal(portalName) // it is closed
		return noPortal(portalName), nil
	}
	if res := portal.Result; res != nil && !res.Empty {
		if connTx.IsFailed() {
			return &extendedMessageError{Code: "25P02", Message: abortedBlockMessage, Routine: "postmaster.handleExecuteFrame"}, nil
		}
		if res.Fields == nil {
			failExplicitBlock(connTx)
			return &extendedMessageError{Code: "55000", Message: portalNotRunnable(portalName).Message, Routine: "postmaster.handleExecuteFrame"}, nil
		}
	}

	// COPY from an extended Execute (exec_execute_message → PortalRun →
	// DoCopy): COPY TO STDOUT streams CopyOutResponse/CopyData/CopyDone and
	// its CommandComplete; COPY FROM STDIN answers CopyInResponse and the
	// message loop then reads the client's CopyData. Neither writes
	// ReadyForQuery — the client's Sync does. psql refuses COPY in a
	// pipeline once it sees the copy response (psql 001_basic). M0095-0004c4.
	if portal.Result == nil && s.cfg.hasStorage() {
		if leadingKeyword(portal.Statement.Query) == "COPY" {
			ext := &copyExt{}
			st, cerr := s.dispatchCopyViaExecutor(ctx, w, portal.Statement.Query, connTx, sess, ext)
			if cerr != nil && !errors.Is(cerr, errQueryErrorSent) {
				return nil, cerr
			}
			if ext.failed {
				failExplicitBlock(connTx)
				state.syncRequired = true
				return nil, nil
			}
			state.pendingCopyIn = st
			portal.Result = &extendedQueryResult{} // it cannot be run again
			return nil, nil
		}
	}

	// exec_execute_message. An empty query returns before ResetUsage there,
	// so it logs nothing.
	usage := startStatementUsage(sess)
	if !connTx.InExplicit() {
		sess.BeginImplicitTransaction(false) // lasts until Sync
	}
	defer func() {
		if em == nil && werr == nil && !portal.Result.Empty {
			s.showUsage(usage, "EXECUTE MESSAGE STATISTICS", sess, connTx)
		}
	}()

	if portal.Result == nil || portal.cur != nil && !portal.cur.AtEnd {
		res, qerr := s.executeExtendedQuery(ctx, w, sess, portal, maxRows, state.ProcNum, state.DBName, connTx)
		if qerr != nil {
			// M0132-S5: the extended message loop had no connTx.Fail() call
			// site at all — its only 'Z' write is the plain ReadyForQuery, so
			// the ReadyForQueryAfterError escape hatch that makes the simple
			// path report 'E' is unavailable here. Marking the block failed is
			// what makes both the status byte and the 25P02 gate work.
			failExplicitBlock(connTx)
			// ParamsErrorCallback (params.c): an error while executing a
			// portal that has bind parameters adds "unnamed portal with
			// parameters: $1 = '…', …" as the outermost CONTEXT line when
			// log_parameter_max_length_on_error is not 0. M0095-0004i4a.
			ctxText := qerr.Context
			if pc := portalParamsContext(portal.Name, portal.Params, sessionIntGUC(sess, "log_parameter_max_length_on_error", 0)); pc != "" {
				if ctxText != "" {
					ctxText += "\n"
				}
				ctxText += pc
			}
			return &extendedMessageError{Code: qerr.Code, Message: qerr.Message, Detail: qerr.Detail, Hint: qerr.Hint, Position: characterPosition(portal.Statement.Query, qerr.Position), Context: ctxText, Object: qerr.Object, Routine: "postmaster.handleExecuteFrame"}, nil
		}
		if len(res.WarnFields) > 0 {
			if err := w.WriteNoticeResponse(res.WarnFields); err != nil {
				return nil, err
			}
		}
		if res.Notice != "" {
			if err := w.WriteNoticeResponse([]libpq.ErrorField{
				{Code: libpq.FieldSeverity, Value: "NOTICE"},
				{Code: libpq.FieldSeverityNonLocal, Value: "NOTICE"},
				{Code: libpq.FieldSQLState, Value: "00000"},
				{Code: libpq.FieldMessage, Value: res.Notice},
			}); err != nil {
				return nil, err
			}
		}
		portal.Result = res
		portal.RowPos = 0
	}

	return s.sendResult(w, sess, portal, maxRows)
}

func (s *Server) handleCloseFrame(state *extendedState, payload []byte) *extendedMessageError {
	pr := payloadReader{buf: payload}
	kind, err := pr.readByte()
	if err != nil {
		return protoViolation("invalid Close message: "+err.Error(), "postmaster.handleCloseFrame")
	}
	name, err := pr.readCString()
	if err != nil {
		return protoViolation("invalid Close message: "+err.Error(), "postmaster.handleCloseFrame")
	}
	if !pr.done() {
		return protoViolation("invalid Close message: trailing bytes", "postmaster.handleCloseFrame")
	}

	switch kind {
	case 'S':
		if name == "" || state.prepared == nil {
			delete(state.statements, name)
		} else {
			state.prepared.Delete(name)
		}
		var err error
		for pname, p := range state.portals {
			if p.Statement != nil && p.Statement.Name == name {
				err = cmp.Or(err, state.dropPortal(pname))
			}
		}
		return portalError(err, "postmaster.handleCloseFrame")
	case 'P':
		return portalError(state.dropPortal(name), "postmaster.handleCloseFrame")
	default:
		return protoViolation("invalid Close message: target must be 'S' or 'P'", "postmaster.handleCloseFrame")
	}
}

// executeExtendedQuery runs the statement of portal, or goes on with it. The rows of
// a SELECT go to the client, at most limit of them if that is above 0 and the portal
// can stay open.
func (s *Server) executeExtendedQuery(ctx context.Context, w *libpq.FrameWriter, sess *misc.SessionRegistry, portal *portalState, limit int32, procNum int32, dbName string, connTx *connTxState) (*extendedQueryResult, *extendedQueryError) {
	query := portal.Statement.Query
	trimmed, matchable, upper, empty := normalizeSimpleQuery(query)
	if empty {
		return &extendedQueryResult{Empty: true}, nil
	}

	// M0132-S5: the aborted-block gate, ahead of every fast path below —
	// a failed block rejects `SELECT 1` / `SHOW` / `SET` too, and those never
	// reach the executor. The simple path gates identically in handleQuery.
	if connTx != nil && connTx.IsFailed() {
		if !allowedInAbortedBlock(upper) {
			return nil, &extendedQueryError{Code: "25P02", Message: abortedBlockMessage}
		}
		// ROLLBACK TO SAVEPOINT unwinds the failure instead of ending the
		// block, so the block becomes usable again (dispatch.go's gate does
		// the same for the simple path).
		if strings.HasPrefix(upper, "ROLLBACK TO") {
			connTx.ClearFailed()
		}
	}

	if strings.EqualFold(matchable, "SELECT 1") {
		return &extendedQueryResult{
			Fields: []libpq.FieldDescription{{
				Name:         "?column?",
				TableOID:     0,
				ColumnAttNum: 0,
				TypeOID:      oidInt4,
				TypeSize:     4,
				TypeModifier: -1,
				Format:       0,
			}},
			Rows:       [][][]byte{{[]byte("1")}},
			CommandTag: "SELECT 1",
		}, nil
	}

	switch {
	case isTransactionReadOnlyGUCStmt(upper) && s.cfg.hasStorage():
		return s.executeExtendedQueryViaExecutor(ctx, w, sess, portal, limit, procNum, dbName, connTx)
	case upper == "SHOW ALL":
		rows := sess.AllDisplay()
		descs := s.gucShortDescriptions()
		out := make([][][]byte, 0, len(rows))
		for _, kv := range rows {
			out = append(out, [][]byte{[]byte(kv.Name), []byte(kv.Value), []byte(descs[strings.ToLower(kv.Name)])})
		}
		return &extendedQueryResult{
			Fields:     showAllFields(),
			Rows:       out,
			CommandTag: "SHOW",
		}, nil
	case strings.HasPrefix(upper, "SHOW "):
		name := strings.TrimSpace(matchable[len("SHOW "):])
		if strings.EqualFold(name, "ALL") {
			rows := sess.AllDisplay()
			descs := s.gucShortDescriptions()
			out := make([][][]byte, 0, len(rows))
			for _, kv := range rows {
				out = append(out, [][]byte{[]byte(kv.Name), []byte(kv.Value), []byte(descs[strings.ToLower(kv.Name)])})
			}
			return &extendedQueryResult{
				Fields:     showAllFields(),
				Rows:       out,
				CommandTag: "SHOW",
			}, nil
		}
		name = strings.Trim(name, " \"'")
		v, eff, ok := sess.GetDisplay(name)
		if !ok {
			return nil, &extendedQueryError{Code: errcodes.UndefinedObject, Message: fmt.Sprintf("unrecognized configuration parameter %q", name)}
		}
		return &extendedQueryResult{
			Fields:     []libpq.FieldDescription{{Name: v.Name, TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0}},
			Rows:       [][][]byte{{[]byte(eff)}},
			CommandTag: "SHOW",
		}, nil
	case strings.HasPrefix(upper, "SET CONSTRAINTS "), isSetTransaction(upper):
		if s.cfg.hasStorage() {
			return s.executeExtendedQueryViaExecutor(ctx, w, sess, portal, limit, procNum, dbName, connTx)
		}
		tag := "SET"
		if strings.HasPrefix(upper, "SET CONSTRAINTS ") {
			tag = "SET CONSTRAINTS"
		}
		return &extendedQueryResult{CommandTag: tag}, nil
	// SET LOCAL SESSION AUTHORIZATION name — must be checked before the
	// generic "SET LOCAL " case below, mirroring server/query.go's
	// simple-query handling (M0119-0004: the extended-protocol fast path
	// previously fell through to the generic case and mis-treated "SESSION"
	// as a GUC name, erroring with "unrecognized configuration parameter").
	case strings.HasPrefix(upper, "SET LOCAL SESSION AUTHORIZATION "),
		upper == "SET LOCAL SESSION AUTHORIZATION":
		if setAuthzGenericSetForm(matchable[len("SET LOCAL SESSION AUTHORIZATION"):]) {
			// No generic_set grammar upstream for SESSION AUTHORIZATION
			// (gram.y:1764/:1774: bare rolename or DEFAULT only), so TO/=
			// spellings must reach the parser-driven path for PG's 42601
			// instead of being applied as a garbage role name. M0134-0155.
			return s.executeExtendedQueryViaExecutor(ctx, w, sess, portal, limit, procNum, dbName, connTx)
		}
		if !sess.InTransactionBlock() {
			return &extendedQueryResult{CommandTag: "SET", WarnFields: setLocalOutsideBlockNotice()}, nil
		}
		if err := s.setSessionAuthorizationFastPath(sess, connTx, matchable, "SET LOCAL SESSION AUTHORIZATION", true); err != nil {
			return nil, setRoleExtendedError(err)
		}
		return &extendedQueryResult{CommandTag: "SET"}, nil
	// SET LOCAL ROLE rolename — must be checked before the generic "SET LOCAL "
	// case below, which would otherwise mis-parse "ROLE rolename" as GUC name
	// "role" (not a config.Registry variable — SET ROLE is tracked entirely
	// via connTx.NonSuperuserRole) and fail with "unrecognized configuration
	// parameter". Mirrors server/query.go's simple-query handling. M0119-0004.
	// SET [LOCAL] TIME ZONE: zone_value's forms (INTERVAL qualifiers, LOCAL)
	// need the grammar; without this case the generic "SET " split read
	// "TIME" as the parameter name. Mirrors the simple-query path. M0122-0008.
	case strings.HasPrefix(upper, "SET TIME ZONE "), strings.HasPrefix(upper, "SET LOCAL TIME ZONE "):
		return s.executeExtendedQueryViaExecutor(ctx, w, sess, portal, limit, procNum, dbName, connTx)
	case strings.HasPrefix(upper, "SET LOCAL ROLE "), upper == "SET LOCAL ROLE":
		if !sess.InTransactionBlock() {
			return &extendedQueryResult{CommandTag: "SET", WarnFields: setLocalOutsideBlockNotice()}, nil
		}
		if err := s.setRoleFastPath(sess, connTx, matchable, "SET LOCAL ROLE", true); err != nil {
			return nil, setRoleExtendedError(err)
		}
		return &extendedQueryResult{CommandTag: "SET"}, nil
	case strings.HasPrefix(upper, "SET LOCAL "):
		body := matchable[len("SET LOCAL "):]
		name, value, ok, err := splitSetFlattened(body)
		if !ok && s.cfg.hasStorage() {
			return s.executeExtendedQueryViaExecutor(ctx, w, sess, portal, limit, procNum, dbName, connTx) // the syntax error
		}
		if !ok {
			return nil, &extendedQueryError{Code: errcodes.SyntaxError, Message: fmt.Sprintf("could not parse SET statement: %q", body)}
		}
		if err != nil {
			return nil, &extendedQueryError{Code: errcodes.InvalidParameterValue, Message: err.Error()}
		}
		if err := sess.Set(name, value, true); err != nil {
			return nil, gucSetError(err)
		}
		if !sess.InTransactionBlock() { // it lasts until Sync
			return &extendedQueryResult{CommandTag: "SET", WarnFields: setLocalOutsideBlockNotice()}, nil
		}
		return &extendedQueryResult{CommandTag: "SET"}, nil
	// SET SESSION AUTHORIZATION name — track non-superuser role for privilege
	// checks. Must be checked before the generic "SET " case so splitSet
	// doesn't mis-parse "SESSION AUTHORIZATION name". M0119-0004.
	case strings.HasPrefix(upper, "SET SESSION AUTHORIZATION "),
		upper == "SET SESSION AUTHORIZATION":
		if setAuthzGenericSetForm(matchable[len("SET SESSION AUTHORIZATION"):]) {
			// See the SET LOCAL SESSION AUTHORIZATION case above. M0134-0155.
			return s.executeExtendedQueryViaExecutor(ctx, w, sess, portal, limit, procNum, dbName, connTx)
		}
		if err := s.setSessionAuthorizationFastPath(sess, connTx, matchable, "SET SESSION AUTHORIZATION", false); err != nil {
			return nil, setRoleExtendedError(err)
		}
		return &extendedQueryResult{CommandTag: "SET"}, nil
	// SET ROLE rolename — track the effective role for privilege checks. Must
	// be before the generic "SET " case so "ROLE" is not passed to sess.Set as
	// a GUC name. M0119-0004.
	case strings.HasPrefix(upper, "SET ROLE "), upper == "SET ROLE":
		if err := s.setRoleFastPath(sess, connTx, matchable, "SET ROLE", false); err != nil {
			return nil, setRoleExtendedError(err)
		}
		return &extendedQueryResult{CommandTag: "SET"}, nil
	case strings.HasPrefix(upper, "SET "):
		body := matchable[len("SET "):]
		name, value, ok, err := splitSetFlattened(body)
		if !ok && s.cfg.hasStorage() {
			return s.executeExtendedQueryViaExecutor(ctx, w, sess, portal, limit, procNum, dbName, connTx) // the syntax error
		}
		if !ok {
			return nil, &extendedQueryError{Code: errcodes.SyntaxError, Message: fmt.Sprintf("could not parse SET statement: %q", body)}
		}
		if err != nil {
			return nil, &extendedQueryError{Code: errcodes.InvalidParameterValue, Message: err.Error()}
		}
		if err := sess.Set(name, value, false); err != nil {
			return nil, gucSetError(err)
		}
		return &extendedQueryResult{CommandTag: "SET"}, nil
	case upper == "RESET ALL":
		sess.ResetAll()
		return &extendedQueryResult{CommandTag: "RESET"}, nil
	// RESET SESSION AUTHORIZATION / RESET ROLE — must be checked before the
	// generic "RESET " case. Split (M0134-0009): RESET SESSION AUTHORIZATION
	// restores the connect-time login user (and clears any active SET ROLE);
	// RESET ROLE only clears the active role, leaving session_user alone.
	case upper == "RESET SESSION AUTHORIZATION":
		if connTx != nil {
			if err := s.setSessionAuthorization(sess, connTx, "", false); err != nil {
				return nil, setRoleExtendedError(err)
			}
		}
		return &extendedQueryResult{CommandTag: "RESET"}, nil
	case upper == "RESET ROLE":
		if connTx != nil {
			if err := s.setRole(sess, connTx, "", false); err != nil {
				return nil, setRoleExtendedError(err)
			}
		}
		return &extendedQueryResult{CommandTag: "RESET"}, nil
	case strings.HasPrefix(upper, "RESET "):
		name := settingName(strings.TrimSpace(matchable[len("RESET "):]))
		if err := sess.Reset(name); err != nil {
			return nil, gucResetError(err)
		}
		return &extendedQueryResult{CommandTag: "RESET"}, nil
	}

	if strings.HasPrefix(upper, "COPY ") {
		return nil, &extendedQueryError{
			Code:    errcodes.FeatureNotSupported,
			Message: "COPY is only supported in the simple query protocol",
		}
	}
	if s.cfg.hasStorage() {
		return s.executeExtendedQueryViaExecutor(ctx, w, sess, portal, limit, procNum, dbName, connTx)
	}

	if len(portal.Params) > 0 {
		return nil, &extendedQueryError{Code: errcodes.FeatureNotSupported, Message: "bind parameters are not supported yet (storage not configured)"}
	}
	return nil, &extendedQueryError{
		Code: errcodes.FeatureNotSupported,
		Message: fmt.Sprintf("query not supported by goopg v0: %q "+
			"(only SELECT 1 / SHOW / SET / RESET are recognised until storage is wired via -D)", trimmed),
	}
}

func (s *Server) describeStatement(state *extendedState, stmt *preparedStatement, sess *misc.SessionRegistry, connTx *connTxState) []libpq.FieldDescription {
	if stmt.NoResult {
		return nil
	}
	return s.describeExtendedQuery(state.ctx, stmt.Query, sess, state.DBName, stmt.DeclaredTypes, connTx)
}

func (s *Server) describeExtendedQuery(ctx context.Context, query string, sess *misc.SessionRegistry, dbName string, declared []catalog.Type, connTx *connTxState) []libpq.FieldDescription {
	_, matchable, upper, empty := normalizeSimpleQuery(query)
	if empty {
		return nil
	}
	if strings.EqualFold(matchable, "SELECT 1") {
		return []libpq.FieldDescription{{
			Name:         "?column?",
			TableOID:     0,
			ColumnAttNum: 0,
			TypeOID:      oidInt4,
			TypeSize:     4,
			TypeModifier: -1,
			Format:       0,
		}}
	}
	switch {
	case upper == "SHOW ALL":
		return showAllFields()
	case strings.HasPrefix(upper, "SHOW "):
		name := strings.TrimSpace(matchable[len("SHOW "):])
		name = strings.Trim(name, " \"'")
		if strings.EqualFold(name, "ALL") {
			return showAllFields()
		}
		if name == "" {
			name = "?column?"
		}
		return []libpq.FieldDescription{{Name: name, TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0}}
	case strings.HasPrefix(upper, "FETCH") && connTx != nil:
		// UtilityTupleDescriptor: the cursor's columns.
		if stmts, err := parser.Parse(query); err == nil && len(stmts) == 1 {
			if f, ok := stmts[0].(*parser.FetchStmt); ok {
				if cur, found := connTx.cursorLookup(f.CursorName); found {
					return s.cursorFields(cur, resolveConnDBOid(s.cfg.Catalog, dbName))
				}
			}
		}
		return nil
	}
	if isTransactionOrCursorKeyword(leadingKeyword(query)) {
		return nil
	}
	if s.cfg.hasStorage() {
		// Plan the statement to learn its output schema. Errors here
		// are non-fatal — we just fall back to NoData and let the
		// follow-up Execute surface a real error.
		if fields, ok := s.describeViaPlanner(ctx, query, sess, dbName, declared); ok {
			return fields
		}
	}
	return nil
}

// describeViaPlanner parses+plans the query and converts the
// planner's output schema into a wire-protocol RowDescription. The
// caller dispatches based on whether the result is non-empty: an
// empty schema (write-only statement, transaction verb, etc.) is
// signalled to the wire layer as NoData. Errors return ok=false; the
// real error will surface during Execute.
func (s *Server) describeViaPlanner(ctx context.Context, query string, sess *misc.SessionRegistry, dbName string, declared []catalog.Type) ([]libpq.FieldDescription, bool) {
	// M0132-S13: read the output schema from the cross-session plan cache when
	// possible, so a per-iteration Describe (pgbench's PQexecPrepared sends a
	// Describe Portal per execution) no longer re-parses+re-plans — the -S hot
	// path (S11's O-XP-1 profile: 13.4% cum). The cache is DDL-invalidated by
	// the Execute path exactly as it is here. Using sessionPlanCatalog (instead
	// of the bare s.cfg.Catalog this function used before) makes Describe and
	// Execute plan on the SAME catalog, so a Describe describes the plan the
	// following Execute actually runs — the previous divergence meant a session
	// with search_path/enable_seqscan/temp overrides could see the two disagree.
	connDBOid := resolveConnDBOid(s.cfg.Catalog, dbName)
	// B-18 commit 1: keyed by planner context (see dispatch_extended.go) —
	// Get and Put must use the identical fingerprint.
	cacheFP := s.extendedFingerprint(sess, declared)
	lockEpoch := executor.ExclusiveLockEpoch()
	var node optimizer.Node
	keep := ""
	if s.pc != nil && !sessionTempInheritanceActive(s.cfg.Catalog) && !partitionDetachPending(s.cfg.Catalog) && !inheritanceChangePending(s.cfg.Catalog) {
		if cached, _, ok := s.pc.Get(planCacheKey(query, connDBOid, cacheFP)); ok {
			node = cached
		} else if r, ok := s.pc.results.get(planCacheKey(query, connDBOid, cacheFP)); ok && r.epoch == lockEpoch {
			return slices.Clone(r.fields), true
		} else {
			stmts, err := parser.Parse(query)
			if err != nil || len(stmts) != 1 {
				return nil, false
			}
			var perr error
			var schemaOnly bool
			planCat := withParamTypes(sessionPlanCatalog(sess, s.cfg.Catalog, connDBOid), declared)
			node, schemaOnly, perr = planForSchemaOnly(stmts[0], planCat, sessionPlannerSettings(sess).WithContext(ctx))
			if perr != nil {
				return nil, false
			}
			if !schemaOnly && planCacheIsCacheable(node) {
				s.pc.Put(planCacheKey(query, connDBOid, cacheFP), node, lockEpoch)
			} else if schemaOnly || optimizer.HasForeignScan(node) {
				keep = planCacheKey(query, connDBOid, cacheFP)
			}
		}
	} else {
		stmts, err := parser.Parse(query)
		if err != nil || len(stmts) != 1 {
			return nil, false
		}
		var perr error
		node, perr = planForSchema(stmts[0], withParamTypes(sessionPlanCatalog(sess, s.cfg.Catalog, connDBOid), declared), sessionPlannerSettings(sess).WithContext(ctx))
		if perr != nil {
			return nil, false
		}
	}
	schema := node.Output()
	if schema == nil {
		// Write-only / DDL / transaction — no result set at all → NoData.
		if keep != "" {
			s.pc.results.put(keep, resultFields{nil, lockEpoch})
		}
		return nil, true
	}
	// A non-nil but zero-length schema is a zero-column read (e.g.
	// `SELECT FROM t`, `SELECT;`): PostgreSQL Describe replies with a
	// RowDescription carrying 0 fields, NOT NoData. Returning a non-nil
	// empty slice signals that to describeExtendedQuery's callers.
	fields := make([]libpq.FieldDescription, len(schema))
	for i, sc := range schema {
		fields[i] = wireFieldDescription(s.cfg.Catalog, connDBOid, sc.Name, sc.Type)
		fields[i].TableOID, fields[i].ColumnAttNum = sc.OrigTable, uint16(sc.OrigCol) // resorigtbl / resorigcol (M0149-0001h1a40)
		setWireTypeOverride(&fields[i], sc.WireOverride())
	}
	if keep != "" {
		s.pc.results.put(keep, resultFields{slices.Clone(fields), lockEpoch})
	}
	return fields, true
}

// setSessionAuthorizationFastPath applies a `SET [LOCAL] SESSION
// AUTHORIZATION name` statement's role change, shared by the extended-query
// protocol's SET fast path (executeExtendedQuery). prefix is the exact keyword
// sequence to strip ("SET SESSION AUTHORIZATION" or "SET LOCAL SESSION
// AUTHORIZATION"); matchable is the ';'-stripped statement text. Mirrors
// server/query.go's handleQuery SET SESSION AUTHORIZATION cases. M0119-0004.
func (s *Server) setSessionAuthorizationFastPath(sess *misc.SessionRegistry, connTx *connTxState, matchable, prefix string, local bool) error {
	if connTx == nil {
		return nil
	}
	return s.setSessionAuthorization(sess, connTx, setRoleNameText(stripSetToOrEquals(matchable[len(prefix):])), local)
}

// setRoleFastPath is setSessionAuthorizationFastPath's SET ROLE / SET LOCAL
// ROLE sibling. M0119-0004.
func (s *Server) setRoleFastPath(sess *misc.SessionRegistry, connTx *connTxState, matchable, prefix string, local bool) error {
	if connTx == nil {
		return nil
	}
	return s.setRole(sess, connTx, setRoleNameText(stripSetToOrEquals(matchable[len(prefix):])), local)
}

// setRoleExtendedError is setRoleError for the extended protocol.
func setRoleExtendedError(err error) *extendedQueryError {
	code, msg := setRoleError(err)
	return &extendedQueryError{Code: code, Message: msg}
}

func normalizeSimpleQuery(query string) (trimmed string, matchable string, upper string, empty bool) {
	trimmed = strings.TrimSpace(query)
	if trimmed == "" {
		return "", "", "", true
	}
	matchable = dropSessionScope(strings.TrimSpace(strings.TrimRight(trimmed, ";")))
	// Only the first words are looked at, or all of a short text.
	upper = strings.ToUpper(matchable[:min(len(matchable), 100)])
	return trimmed, matchable, upper, false
}

func inferParamCount(query string) int {
	maxNum := 0
	for i := 0; i < len(query); i++ {
		if end := skipQuoted(query, i); end > i {
			i = end - 1
			continue
		}
		if query[i] != '$' || i > 0 && isIdentByte(query[i-1]) {
			continue
		}
		n := 0
		for i+1 < len(query) && query[i+1] >= '0' && query[i+1] <= '9' {
			i++
			n = n*10 + int(query[i]-'0')
		}
		maxNum = max(maxNum, n)
	}
	return maxNum
}

// skipQuoted returns the end of the literal, quoted name or comment that starts
// at i, or i: a $1 in there is no parameter.
func skipQuoted(q string, i int) int {
	until := func(from int, end string) int {
		if n := strings.Index(q[from:], end); n >= 0 {
			return from + n + len(end)
		}
		return len(q)
	}
	switch c := q[i]; {
	case c == '\'' && i > 0 && (q[i-1] == 'e' || q[i-1] == 'E') && (i == 1 || !isIdentByte(q[i-2])):
		for j := i + 1; j < len(q); j++ {
			if q[j] == '\\' {
				j++
			} else if q[j] == c {
				return j + 1
			}
		}
		return len(q)
	case c == '\'' || c == '"':
		return until(i+1, q[i:i+1])
	case strings.HasPrefix(q[i:], "--"):
		return until(i, "\n")
	case strings.HasPrefix(q[i:], "/*"):
		depth, j := 1, i+2
		for ; j < len(q) && depth > 0; j++ {
			if strings.HasPrefix(q[j:], "/*") {
				depth, j = depth+1, j+1
			} else if strings.HasPrefix(q[j:], "*/") {
				depth, j = depth-1, j+1
			}
		}
		return min(j, len(q))
	case c == '$' && (i == 0 || !isIdentByte(q[i-1])):
		j := i + 1
		for j < len(q) && isIdentByte(q[j]) && (j > i+1 || q[j] < '0' || q[j] > '9') {
			j++
		}
		if j < len(q) && q[j] == '$' {
			return until(j+1, q[i:j+1])
		}
	}
	return i
}

// receiveParam is exec_bind_message's binary branch.
func (s *Server) receiveParam(b []byte, t catalog.Type, n int, dbName string) (boundParam, *extendedMessageError) {
	em := &extendedMessageError{Code: errcodes.Code("42P18"), Message: fmt.Sprintf("could not determine data type of parameter $%d", n), Routine: "postmaster.handleBindFrame"}
	if t.Name == "" {
		return boundParam{}, em
	}
	d, err := executor.ReceiveBindParam(s.cfg.Catalog, resolveConnDBOid(s.cfg.Catalog, dbName), t, append([]byte(nil), b...))
	if err != nil {
		em.Code, em.Message = "22P03", fmt.Sprintf("incorrect binary data format in bind parameter %d", n)
		if ee, ok := err.(*executor.ExecError); ok {
			em.Code, em.Message, em.Detail, em.Hint = errcodes.Code(ee.Code), ee.Message, ee.Detail, ee.Hint
		}
		return boundParam{}, em
	}
	return boundParam{Text: string(d.AppendValueText(nil)), Type: t, Received: true, Datum: d}, nil
}

func bindFormatCode(codes []uint16, idx int) uint16 {
	if len(codes) == 0 {
		return 0
	}
	if len(codes) == 1 {
		return codes[0]
	}
	return codes[idx]
}

// missingPreparedStatement renders the "prepared statement not found" error the
// Bind and Describe-statement handlers both raise. PostgreSQL special-cases the
// UNNAMED statement: `FetchPreparedStatement` is only consulted for a non-empty
// name, and the empty name falls through to `unnamed_stmt_psrc == NULL`, which
// reports a message carrying no name at all (postgres.c:1665-1671 for Bind,
// postgres.c:2661-2669 for Describe). Both sites share ERRCODE_UNDEFINED_PSTATEMENT.
// Keeping the two callers on one helper is deliberate: they are sibling paths
// over the same lookup and diverged silently before. M0134-0157.
func missingPreparedStatement(name, routine string) *extendedMessageError {
	msg := fmt.Sprintf("prepared statement %q does not exist", name)
	if name == "" {
		msg = "unnamed prepared statement does not exist"
	}
	return &extendedMessageError{
		Code:    errcodes.InvalidSQLStatementName,
		Message: msg,
		Routine: routine,
	}
}

func protoViolation(msg, routine string) *extendedMessageError {
	return &extendedMessageError{Code: errcodes.ProtocolViolation, Message: msg, Routine: routine}
}

type payloadReader struct {
	buf []byte
	off int
}

func (pr *payloadReader) readByte() (byte, error) {
	if pr.off >= len(pr.buf) {
		return 0, fmt.Errorf("unexpected end of payload")
	}
	v := pr.buf[pr.off]
	pr.off++
	return v, nil
}

func (pr *payloadReader) readUint16() (uint16, error) {
	if pr.off+2 > len(pr.buf) {
		return 0, fmt.Errorf("unexpected end of payload")
	}
	v := binary.BigEndian.Uint16(pr.buf[pr.off : pr.off+2])
	pr.off += 2
	return v, nil
}

func (pr *payloadReader) readUint32() (uint32, error) {
	if pr.off+4 > len(pr.buf) {
		return 0, fmt.Errorf("unexpected end of payload")
	}
	v := binary.BigEndian.Uint32(pr.buf[pr.off : pr.off+4])
	pr.off += 4
	return v, nil
}

func (pr *payloadReader) readInt32() (int32, error) {
	v, err := pr.readUint32()
	if err != nil {
		return 0, err
	}
	return int32(v), nil
}

func (pr *payloadReader) readBytes(n int) ([]byte, error) {
	if n < 0 {
		return nil, fmt.Errorf("negative byte length")
	}
	if pr.off+n > len(pr.buf) {
		return nil, fmt.Errorf("unexpected end of payload")
	}
	v := pr.buf[pr.off : pr.off+n]
	pr.off += n
	return v, nil
}

func (pr *payloadReader) readCString() (string, error) {
	if pr.off >= len(pr.buf) {
		return "", fmt.Errorf("unexpected end of payload")
	}
	start := pr.off
	for pr.off < len(pr.buf) && pr.buf[pr.off] != 0 {
		pr.off++
	}
	if pr.off >= len(pr.buf) {
		return "", fmt.Errorf("unterminated C string")
	}
	s := string(pr.buf[start:pr.off])
	pr.off++
	return s, nil
}

func (pr *payloadReader) done() bool { return pr.off == len(pr.buf) }
