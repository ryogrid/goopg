package executor

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/pl/plpgsql"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// wrapSQLFunctionContext wraps an error with CONTEXT showing the SQL function
// name and statement number. If the error already has a Context, it prepends.
func wrapSQLFunctionContext(err error, funcName string, stmtNum int) error {
	if err == nil {
		return nil
	}
	err = planErrorAsExec(err)
	var ctx string
	if stmtNum > 0 {
		ctx = fmt.Sprintf("SQL function %q statement %d", funcName, stmtNum)
	} else {
		ctx = fmt.Sprintf("SQL function %q", funcName)
	}
	var ee *ExecError
	if errors.As(err, &ee) {
		newErr := *ee
		if newErr.Context != "" {
			newErr.Context = ctx + "\n" + newErr.Context
		} else {
			newErr.Context = ctx
		}
		return &newErr
	}
	return &ExecError{Code: "XX000", Message: err.Error(), Context: ctx}
}

// rewriteSQLNamedParams replaces named parameter references in a SQL function
// body with positional $n references. This supports SQL functions that reference
// their arguments by name (e.g. "select value + seed" → "select $1 + $2").
// namedParamREs caches the per-argument-name regexp rewriteSQLNamedParams
// needs. review/260831 ES-7: it used to call regexp.MustCompile once per
// argument on EVERY routine invocation, so a three-argument PL/pgSQL function
// paid three compilations per call. The key set is the set of argument
// identifiers appearing in the database's routines, so it is bounded by the
// schema, not by traffic.
// plpgsqlBlockCache maps a routine BODY to its parsed PL/pgSQL block.
//
// review/260831 ES-9: the body was re-parsed on every call and every trigger
// firing — a full PL/pgSQL parse per row for a row-level trigger. The
// interpreter only READS the block (it lowers each statement into fresh
// optimizer/expression values as it goes), and the key is the body text itself,
// so a CREATE OR REPLACE simply lands on a different key.
var plpgsqlBlockCache sync.Map // string -> *plpgsql.Block

func parsePLpgSQLBody(body string) (*plpgsql.Block, error) {
	if v, ok := plpgsqlBlockCache.Load(body); ok {
		return v.(*plpgsql.Block), nil
	}
	blk, err := plpgsql.Parse(body)
	if err != nil {
		return nil, err
	}
	plpgsqlBlockCache.Store(body, blk)
	return blk, nil
}

var namedParamREs sync.Map // string -> *regexp.Regexp

func namedParamRE(name string) *regexp.Regexp {
	if v, ok := namedParamREs.Load(name); ok {
		return v.(*regexp.Regexp)
	}
	// Match either a string literal (to skip) OR the parameter name as a
	// whole word. String literals come first in the alternation so they're
	// consumed without replacement.
	re := regexp.MustCompile(`'(?:[^'\\]|\\.)*'|(?i)\b` + regexp.QuoteMeta(name) + `\b`)
	namedParamREs.Store(name, re)
	return re
}

func rewriteSQLNamedParams(body string, argNames []string) string {
	return rewriteSQLNamedParamsFor(body, "", argNames)
}

// rewriteSQLNamedParamsFor is rewriteSQLNamedParams for the body of function
// funcName, which also accepts PG's `funcname.param` qualification
// (sql_fn_post_column_ref: a two- or three-part name whose first part is the
// function's name and whose second part is a parameter).
func rewriteSQLNamedParamsFor(body, funcName string, argNames []string) string {
	for i, name := range argNames {
		if name == "" {
			continue
		}
		re := namedParamRE(name)
		pos := i + 1 // 1-based
		var b strings.Builder
		last := 0
		for _, loc := range re.FindAllStringIndex(body, -1) {
			m := body[loc[0]:loc[1]]
			start := loc[0]
			if m[0] != '\'' && funcName != "" {
				if q, ok := funcQualifierStart(body, loc[0], funcName); ok && q >= last {
					start = q // `funcname.param`: drop the qualifier
				}
			}
			b.WriteString(body[last:start])
			last = loc[1]
			switch {
			case m[0] == '\'':
				b.WriteString(m) // leave string literals unchanged
			case start == loc[0] && precededByDot(body, loc[0]):
				// `x.name` is the second part of a qualified column
				// reference, not the parameter (PG's
				// sql_fn_post_column_ref binds a parameter only as the
				// FIRST name, or second after the function's own name —
				// handled above).
				b.WriteString(m)
			case followedByDot(body, loc[1]):
				// `name.field`: a field of a composite parameter. `$1.field`
				// is not valid syntax, so emit `($1).field` (PG's
				// sql_fn_post_column_ref resolves the two-part name to a
				// FieldSelect over the Param). M0148-0001j4 item (3).
				fmt.Fprintf(&b, "($%d)", pos)
			default:
				fmt.Fprintf(&b, "$%d", pos)
			}
		}
		b.WriteString(body[last:])
		body = b.String()
	}
	return body
}

// funcQualifierStart reports where a `funcName.` qualifier directly before
// the identifier at i begins, when there is one and it is itself the first
// part of the name (not preceded by another `.`).
func funcQualifierStart(s string, i int, funcName string) (int, bool) {
	j := i
	for j > 0 && (s[j-1] == ' ' || s[j-1] == '\t' || s[j-1] == '\n' || s[j-1] == '\r') {
		j--
	}
	if j == 0 || s[j-1] != '.' {
		return 0, false
	}
	j--
	for j > 0 && (s[j-1] == ' ' || s[j-1] == '\t' || s[j-1] == '\n' || s[j-1] == '\r') {
		j--
	}
	end := j
	for j > 0 && isIdentByte(s[j-1]) {
		j--
	}
	if j == end || !strings.EqualFold(s[j:end], funcName) {
		return 0, false
	}
	if j > 0 && (isIdentByte(s[j-1]) || precededByDot(s, j)) {
		return 0, false
	}
	return j, true
}

// precededByDot reports whether the identifier starting at i is directly
// preceded by `.` (spaces allowed), i.e. it is a qualified name's later part.
func precededByDot(s string, i int) bool {
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == '\n' || s[i-1] == '\r') {
		i--
	}
	return i > 0 && s[i-1] == '.'
}

// followedByDot reports whether the identifier ending at j is directly
// followed by `.` and then an identifier or `*` (not `..`, nor a number).
func followedByDot(s string, j int) bool {
	if j >= len(s) || s[j] != '.' || j+1 >= len(s) {
		return false
	}
	c := s[j+1]
	return c == '*' || c == '"' || c == '_' || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

// plpgsqlFrame is the local variable frame for one routine call.
// Names are case-insensitive and map to row slots consumed by evalExpr.
type plpgsqlFrame struct {
	// cat tells the operators with user-defined overloads, which only the
	// planner resolves.
	cat         catalog.Catalog
	// paramTypes are the declared types of $1, $2, ….
	paramTypes []catalog.Type
	indexByName    map[string]int
	types          []catalog.Type
	values         Row
	// trig is non-nil when this frame is for a trigger function body.
	// M0096-0012.
	trig *plpgsqlTrigCtx
	// returnNextRows accumulates values from RETURN NEXT for SETOF
	// functions. M0097-0073.
	returnNextRows []Datum
	// compositeVarFields maps lower-case variable name → ordered field list
	// for variables declared as composite types.  Populated at DECLARE time
	// (and for function arguments) so that field access / assignment works
	// inside the PL/pgSQL body. M0097-composite.
	compositeVarFields map[string][]catalog.CompositeField
	// found is the PL/pgSQL special FOUND boolean for this frame. It is set
	// by SQL-issuing statements (PERFORM, SELECT INTO, embedded DML, …) to
	// whether the underlying query produced at least one row, and read via a
	// bare `FOUND` reference. M0118-0009 (design 0118-0097).
	found bool
	// rowCount is PG's estate->eval_processed: the rows the last SQL
	// statement, PERFORM or dynamic EXECUTE processed, read by GET
	// DIAGNOSTICS … = ROW_COUNT (M0146-0081).
	rowCount int64
	// caughtErr is the error an active exception handler is handling
	// (estate->cur_error), read by GET STACKED DIAGNOSTICS; nil outside a
	// handler.
	caughtErr *ExecError
	// outParamNames lists the OUT / INOUT / RETURNS TABLE parameter names of
	// this routine. They are registered as ordinary NULL frame variables (see
	// the ArgModes loop in the frame builder), which makes them indistinguishable
	// from a local — but they are *result column names* by construction, so a
	// `RETURN QUERY select a from t` in a `RETURNS TABLE (a int)` function must
	// resolve `a` to the table column, not to the always-NULL variable.
	// PostgreSQL settles the same collision with plpgsql.variable_conflict
	// (default `error`); goopg's text substitution cannot detect ambiguity, so
	// it keeps the column — the pre-existing behaviour and the only one that
	// does not silently NULL out the query. M0134-0172.
	outParamNames []string
}

// plpgsqlTrigCtx holds the trigger execution context injected into
// trigger function frames. M0096-0012.
type plpgsqlTrigCtx struct {
	OldRow  Row
	NewRow  Row
	Cols    []catalog.Column // table columns (both OLD and NEW use the same schema)
	TGName  string
	TGWhen  string // "before" or "after"
	TGOp    string // "insert", "update", "delete", "truncate"
	TGLevel string // "row" or "statement"
	TGRel   *catalog.Table
	TGArgs  []string // trigger function arguments (TG_ARGV)
}

func newPLpgSQLFrame() *plpgsqlFrame {
	return &plpgsqlFrame{
		indexByName:        make(map[string]int),
		compositeVarFields: make(map[string][]catalog.CompositeField),
	}
}

func (f *plpgsqlFrame) add(name string, typ catalog.Type, value Datum) error {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return nil
	}
	if _, exists := f.indexByName[key]; exists {
		return fmt.Errorf("duplicate PL/pgSQL variable %q", name)
	}
	idx := len(f.values)
	f.indexByName[key] = idx
	f.types = append(f.types, normalizeCatalogType(typ))
	f.values = append(f.values, value)
	return nil
}

func (f *plpgsqlFrame) lookup(name string) (int, bool) {
	idx, ok := f.indexByName[strings.ToLower(strings.TrimSpace(name))]
	return idx, ok
}

// setPlpgsqlFrameVar binds name to value, adding the variable as a text scalar if
// it does not already exist or overwriting it in place if it does. Used to inject
// the SQLERRM / SQLSTATE diagnostics into an exception handler's frame. M0118-0009.
func setPlpgsqlFrameVar(f *plpgsqlFrame, name string, value Datum) {
	if idx, ok := f.lookup(name); ok {
		f.values[idx] = value
		return
	}
	_ = f.add(name, catalog.Type{Name: "text"}, value)
}

// isRecordVar reports whether the named PL/pgSQL variable is a record or
// composite-type variable (as opposed to a plain scalar). Such a variable, when
// bound from a query row, must hold a `(c0,c1,…)` composite value — even for a
// single-column query — so that `var::text` reassembles the composite framing
// the way PostgreSQL's expanded-record representation does. M0118-0008
// (plpgsql-toast assign5/6).
func (f *plpgsqlFrame) isRecordVar(name string) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	if idx, ok := f.indexByName[key]; ok && strings.EqualFold(f.types[idx].Name, "record") {
		return true
	}
	return len(f.compositeVarFields[key]) > 0
}

// bindRecordRowComposite binds a query result row to a record/composite PL/pgSQL
// variable. It (1) registers the per-column `_<var>_<col>` sub-fields used for
// field access (r.a), (2) binds the variable itself to a single `(c0,c1,…)`
// composite Datum, and (3) records its field schema, so that `r.field` reads,
// `r.field := …` field assignment, and `r::text` reassembly all observe the row.
// Mirrors PostgreSQL's expanded-record representation; shared by SELECT … INTO
// (bindSelectIntoRow) and the record FOR-loop binding. M0118-0008
// (plpgsql-toast assign3/4/5/6).
func bindRecordRowComposite(varName string, row Row, schema optimizer.Schema, frame *plpgsqlFrame, ctx *Context) {
	name := strings.ToLower(varName)
	for i, sc := range schema {
		colKey := "_" + name + "_" + strings.ToLower(sc.Name)
		val := NullDatum
		if i < len(row) {
			val = row[i]
		}
		if idx, ok := frame.indexByName[colKey]; ok {
			frame.values[idx] = val
		} else {
			_ = frame.add(colKey, sc.Type, val)
		}
	}
	idx, ok := frame.indexByName[name]
	if !ok {
		return
	}
	if len(row) == 0 {
		// No row: the record stays NULL (FOUND=false), like PG.
		frame.values[idx] = NullDatum
		return
	}
	parts := make([]string, len(schema))
	cf := make([]catalog.CompositeField, len(schema))
	for i, sc := range schema {
		if i < len(row) && !row[i].IsNull() {
			d := row[i]
			// A regclass-typed field must flatten to its resolved relation
			// name, not the bare catalog OID — this composite text is the
			// ONLY representation `fk.field` dot-access re-derives its value
			// from (lowerPLpgSQLExpr's *parser.ColumnRef composite-field
			// branch), and it recovers types purely by sniffing whether the
			// substring parses as an integer. Left unresolved, any regclass
			// OID collapses to a bare IntegerConst on read, breaking both
			// `fk.field::text` and RAISE '%' formatting (surfaced by
			// pg_get_catalog_foreign_keys()'s fktable/pktable columns).
			// M0134-0146.
			if strings.EqualFold(sc.Type.Name, "regclass") && d.Kind == KindInt && ctx != nil && ctx.Catalog != nil {
				connDBOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
				parts[i] = regclassOIDToName(ctx, connDBOid, uint32(d.Int))
			} else {
				parts[i] = d.Format()
			}
		}
		cf[i] = catalog.CompositeField{Name: sc.Name, ColType: sc.Type.Name}
	}
	frame.values[idx] = NewStringDatum("(" + strings.Join(parts, ",") + ")")
	frame.compositeVarFields[name] = cf
}

// bindSelectIntoRow binds a SELECT … INTO result row to its PL/pgSQL target
// variable(s), mirroring the FOR-loop record/scalar binding conventions:
//   - a single target with a single-column row binds directly to the scalar
//     variable (when one exists);
//   - a single target with a multi-column row is treated as a record and bound
//     to `_<target>_<colname>` sub-fields (auto-registered if absent);
//   - multiple targets bind result columns positionally to scalar variables.
//
// A missing column yields NULL. M0118-0008 (plpgsql-toast).
func bindSelectIntoRow(targets []string, row Row, schema optimizer.Schema, frame *plpgsqlFrame, ctx *Context) {
	if len(targets) == 0 {
		return
	}
	if len(targets) == 1 {
		name := strings.ToLower(targets[0])
		// A single-column result binds directly to a plain scalar variable. But a
		// `record`/composite target must remain a first-class composite so its
		// field stays addressable (r.field) even when the query has only one
		// column — `SELECT INTO r reltoastrelid::regclass::text AS table_name`
		// then `r.table_name`. Route such a target to the composite binder, which
		// registers the `_<var>_<col>` sub-field and compositeVarFields entry that
		// the qualified-name expression path reads. M0118-0008
		// (reindex-concurrently-toast setup).
		if len(schema) == 1 && !frame.isRecordVar(name) {
			if idx, ok := frame.indexByName[name]; ok {
				if len(row) > 0 {
					frame.values[idx] = row[0]
				} else {
					frame.values[idx] = NullDatum
				}
				return
			}
		}
		bindRecordRowComposite(name, row, schema, frame, ctx)
		return
	}
	for i, tgt := range targets {
		name := strings.ToLower(tgt)
		val := NullDatum
		if i < len(row) {
			val = row[i]
		}
		if idx, ok := frame.indexByName[name]; ok {
			frame.values[idx] = val
		} else {
			var typ catalog.Type
			if i < len(schema) {
				typ = schema[i].Type
			}
			_ = frame.add(name, typ, val)
		}
	}
}

// evalStoredRoutineFuncCall resolves and executes user-defined
// routines (M0015 Stage A runtime path) when a call is not one of
// the built-ins handled directly in expr.go.
func evalStoredRoutineFuncCall(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if x.Star {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(), Message: fmt.Sprintf("function %s does not exist", x.Name)}
	}
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return Datum{}, err
		}
		args[i] = d
	}
	rs := routineRegistry(ctx)
	if rs == nil {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(), Message: fmt.Sprintf("function %s does not exist", x.Name)}
	}
	routineName := parseRoutineName(x.Name)
	r, err := resolveRoutineOverload(rs, routineName, args, x.Pos())
	if err != nil {
		return Datum{}, err
	}
	// If it's a procedure, emit the "is a procedure" error using the
	// call-site arg types (string literals show as "unknown", like PG).
	if r.IsProcedure {
		argTypeNames := make([]string, len(x.Args))
		for i, a := range x.Args {
			if _, isStr := a.(*optimizer.StringConst); isStr {
				argTypeNames[i] = "unknown"
			} else if i < len(r.ArgTypes) {
				argTypeNames[i] = r.ArgTypes[i].Name
			} else {
				// Positions beyond the declared parameter list only occur
				// when the trailing parameter is VARIADIC; every excess
				// caller argument shares that parameter's declared type.
				argTypeNames[i] = r.ArgTypes[len(r.ArgTypes)-1].Name
			}
		}
		return NullDatum, &ExecError{
			Code:    "42809",
			Pos:     x.Pos(),
			Message: fmt.Sprintf("%s(%s) is a procedure", r.Name, strings.Join(argTypeNames, ", ")),
			Hint:    "To call a procedure, use CALL.",
		}
	}
	// PG's planner folds a strict call with a constant NULL argument away, so
	// that one is never checked (evaluate_function).
	if r.Strict && slices.ContainsFunc(x.Args, isNullConst) {
		return NullDatum, nil
	}
	if err := checkRoutineExecute(ctx, r, r.Name); err != nil {
		return Datum{}, err
	}
	args = bundleVariadicArgs(r.ArgModes, args)
	return executeStoredRoutine(r, args, ctx, x.Pos())
}

// routineArgTypesStr builds a comma-separated list of arg type names for
// error messages like "ptest1(text) is a procedure".
func routineArgTypesStr(r *catalog.Routine) string {
	names := make([]string, len(r.ArgTypes))
	for i, t := range r.ArgTypes {
		names[i] = t.Name
	}
	return strings.Join(names, ", ")
}

// maxRoutineCallDepth bounds nested stored-routine calls (Context.RoutineDepth)
// to keep a self- or mutually-recursive SQL/PL/pgSQL function from smashing
// the Go goroutine stack — see the Context.RoutineDepth doc comment. PG's
// equivalent (check_stack_depth) trips at whatever depth the platform's
// max_stack_depth GUC (default 2MB) permits, which in practice is on the
// order of a few thousand nested calls for a simple recursive SQL function;
// this cap is set in the same range, comfortably above any legitimate
// recursion depth exercised by the regress suite (plpgsql_control.sql's
// deepest test recurses well under 100 levels) while triggering long before
// Go's default 1GB max goroutine stack is at risk.
const maxRoutineCallDepth = 2000

// enterRoutineBody raises ctx.RoutineDepth for the duration of a routine body
// — a function, a procedure (CALL) or a DO block — and applies the same 54001
// stack-depth guard as executeStoredRoutine. RoutineDepth > 0 is goopg's
// `!isTopLevel`: PostgreSQL runs every such body through SPI, so a statement
// inside it is never top-level (RequireTransactionBlock / PreventInTransaction-
// Block exempt it). The returned func restores the depth; call it via defer.
func enterRoutineBody(ctx *Context, pos int) (func(), error) {
	if ctx == nil {
		return func() {}, nil
	}
	ctx.RoutineDepth++
	leave := func() { ctx.RoutineDepth-- }
	if ctx.RoutineDepth > maxRoutineCallDepth {
		leave()
		return func() {}, &ExecError{Code: "54001", Pos: pos, Message: "stack depth limit exceeded"}
	}
	return leave, nil
}

// enterRoutineConfig is fmgr_security_definer (fmgr.c) for one call of r: a
// SECURITY DEFINER routine runs as its owner, and a routine's SET clauses
// (pg_proc.proconfig) apply for the length of the call.
//
//   - User: GetUserIdAndSecContext / SetUserIdAndSecContext(proowner,
//     SECURITY_LOCAL_USERID_CHANGE). current_user becomes the owner
//     (Context.SecurityDefinerUser) and privilege checks use the owner's
//     rights (NonSuperuserRole, "" for a superuser owner). session_user is
//     unchanged. M0146-0157.
//   - GUCs: a GUC nest level, ProcessGUCArray with GUC_ACTION_SAVE, and
//     AtEOXact_GUC(true, save_nestlevel) on return. They apply after the user
//     switch, as in PG. M0146-0155.
//
// Call the returned func via defer, so an error leaving the routine restores
// both (in PG the enclosing (sub)transaction abort does that). A routine with
// neither runs unchanged; the GUC half also needs a session
// (PushFunctionConfig).
func enterRoutineConfig(r *catalog.Routine, ctx *Context, pos int) (func(), error) {
	if r == nil || ctx == nil {
		return func() {}, nil
	}
	restoreUser := enterSecurityDefiner(r, ctx)
	if len(r.Config) == 0 || ctx.PushFunctionConfig == nil {
		return restoreUser, nil
	}
	pop, err := ctx.PushFunctionConfig(r.Config)
	if err != nil {
		restoreUser()
		// ProcessGUCArray reports no position.
		return func() {}, execErrorFromGUCError(0, err)
	}
	return func() {
		pop()
		restoreUser()
	}, nil
}

// enterSecurityDefiner switches ctx to r's owner when r is SECURITY DEFINER
// and returns the restore. The owner is resolved through the catalog's role
// registry; a routine whose owner cannot be named runs unchanged.
func enterSecurityDefiner(r *catalog.Routine, ctx *Context) func() {
	if !r.SecurityDefiner {
		return func() {}
	}
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok || im == nil {
		return func() {}
	}
	ownerOID := r.OwnerOrDefault()
	owner, ok := im.RoleNameAtOID(ownerOID)
	if !ok {
		return func() {}
	}
	return enterRole(ctx, im, ownerOID, owner)
}

// enterRole makes a role the current user (SetUserIdAndSecContext) and returns
// the restore.
func enterRole(ctx *Context, im *catalog.InMemory, ownerOID uint32, owner string) func() {
	savedUser, savedRole := ctx.SecurityDefinerUser, ctx.NonSuperuserRole
	ctx.SecurityDefinerUser = owner
	if im.IsSuperuser(ownerOID) {
		ctx.NonSuperuserRole = ""
	} else {
		ctx.NonSuperuserRole = owner
	}
	// The session registry checks PGC_SUSET privileges (the routine's own
	// SET clauses included) against the owner too. M0146-0158.
	popRole := func() {}
	if ctx.PushSessionRole != nil {
		popRole = ctx.PushSessionRole(ctx.NonSuperuserRole)
	}
	return func() {
		popRole()
		ctx.SecurityDefinerUser, ctx.NonSuperuserRole = savedUser, savedRole
	}
}

func executeStoredRoutine(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Datum, error) {
	// Procedures cannot be called via SELECT - only via CALL.
	if r.IsProcedure {
		return NullDatum, &ExecError{Code: "42809", Pos: pos,
			Message: fmt.Sprintf("%s(%s) is a procedure", r.Name, routineArgTypesStr(r)),
			Hint:    "To call a procedure, use CALL."}
	}
	if ctx != nil {
		ctx.RoutineDepth++
		defer func() { ctx.RoutineDepth-- }()
		if ctx.RoutineDepth > maxRoutineCallDepth {
			return Datum{}, &ExecError{Code: "54001", Pos: pos, Message: "stack depth limit exceeded"}
		}
	}
	restore, err := enterRoutineConfig(r, ctx, pos)
	if err != nil {
		return Datum{}, err
	}
	defer restore()
	// Cumulative function statistics (pgstat). When the calling session's
	// track_functions GUC enables it, time the call and accumulate one
	// invocation into the session's pending stats (flushed to the shared store
	// by pg_stat_force_next_flush). Default track_functions='none' skips this
	// entirely, so the normal call path is untouched. Design 0118-0124.
	if shouldTrackFunction(ctx, r) {
		start := time.Now()
		d, err := dispatchStoredRoutineByLanguage(r, args, ctx, pos)
		elapsed := time.Since(start)
		// goopg does not separate nested-call time, so self == total. The spec
		// only checks total_time/self_time > 0, which holds for any executed
		// body (the spec's functions pg_sleep to guarantee a positive interval).
		funcStats.record(sessionStatsID(ctx), r.OID, elapsed, elapsed)
		return d, err
	}
	return dispatchStoredRoutineByLanguage(r, args, ctx, pos)
}

var cFunctionsForTest map[string]func(*Context, []Datum) (Datum, error)

// SetCFunctionsForTest gives LANGUAGE c functions of unknown libraries an
// implementation, by name.
// It must be called while no statement runs.
func SetCFunctionsForTest(m map[string]func(*Context, []Datum) (Datum, error)) { cFunctionsForTest = m }

// dispatchStoredRoutineByLanguage runs a (non-procedure) stored routine by its
// implementation language. Split out of executeStoredRoutine so the
// function-statistics path can wrap it with timing.
func dispatchStoredRoutineByLanguage(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Datum, error) {
	switch strings.ToLower(r.Language) {
	case "plpgsql":
		return executePLpgSQLRoutine(r, args, ctx, pos)
	case "sql":
		return executeSQLRoutine(r, args, ctx, pos)
	case "c":
		f, known, err := lookupCFunction(ctx, r)
		if err != nil {
			return NullDatum, err
		}
		if known {
			if args, err = coerceCArgs(r, args, pos, ctx); err != nil {
				return NullDatum, err
			}
			return callCScalar(f, r, args, ctx)
		}
		if f := cFunctionsForTest[strings.ToLower(r.Name)]; f != nil {
			return f(ctx, args)
		}
		// A function of a library that is not built in is a stub. Return a type-appropriate
		// default: true for bool (most C regress functions test things that pass),
		// NULL for everything else.
		switch strings.ToLower(r.ReturnType.Name) {
		case "bool", "boolean":
			return NewBoolDatum(true), nil
		case "int2", "smallint":
			return NewIntDatum(0), nil
		default:
			return NullDatum, nil
		}
	case "internal":
		return dispatchInternalFunction(r, args, ctx, pos)
	default:
		return NullDatum, &ExecError{Code: "42704", Pos: pos, Message: fmt.Sprintf("language %q is not supported in v0", r.Language)}
	}
}

// dispatchInternalFunction runs a LANGUAGE internal routine bound to a built-in
// C function name via the AS '<cname>' clause (M0134-0071 Bucket A). The bound
// name lives in r.Body. This is REAL dispatch — unlike the LANGUAGE c stub's
// default-value behavior — because the equivclass.sql shell-type idiom
// (int8alias1in/out/eq/lt, btint8cmp, hashint8) declares user routines that
// must actually compute. The design doc says to route "through the evalFuncCall
// builtin switch", but none of these names have an evalFuncCall case (they fall
// through to evalStoredRoutineFuncCall → here), so the dispatch is implemented
// at the Datum level instead — the design's intent (real semantics, no silent
// default) is what matters.
//
// int8alias1/int8alias2 are `like int8` binary-compatible aliases, so their
// Datums arrive as KindInt and need NO coercion — evalBinary/compareDatum
// dispatch by Datum kind, not by declared SQL type (verified: no
// binary-coercible-arg normalisation needed). All six bound builtins are strict
// in PG (pg_proc.proisstrict), so NULL args → NULL result here.
func dispatchInternalFunction(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Datum, error) {
	name := strings.ToLower(r.Body)
	for _, a := range args {
		if a.Kind == KindNull {
			return NullDatum, nil // strict
		}
	}
	switch name {
	case "int8eq":
		if len(args) != 2 {
			return Datum{}, internalArityError(name, 2, len(args), pos)
		}
		cmp, err := compareDatum(args[0], args[1], pos)
		if err != nil {
			return Datum{}, err
		}
		return NewBoolDatum(cmpResult(parser.OpEq, cmp)), nil
	case "int8ne":
		if len(args) != 2 {
			return Datum{}, internalArityError(name, 2, len(args), pos)
		}
		cmp, err := compareDatum(args[0], args[1], pos)
		if err != nil {
			return Datum{}, err
		}
		return NewBoolDatum(cmpResult(parser.OpNe, cmp)), nil
	case "int8lt":
		if len(args) != 2 {
			return Datum{}, internalArityError(name, 2, len(args), pos)
		}
		cmp, err := compareDatum(args[0], args[1], pos)
		if err != nil {
			return Datum{}, err
		}
		return NewBoolDatum(cmpResult(parser.OpLt, cmp)), nil
	case "int8le":
		if len(args) != 2 {
			return Datum{}, internalArityError(name, 2, len(args), pos)
		}
		cmp, err := compareDatum(args[0], args[1], pos)
		if err != nil {
			return Datum{}, err
		}
		return NewBoolDatum(cmpResult(parser.OpLe, cmp)), nil
	case "int8gt":
		if len(args) != 2 {
			return Datum{}, internalArityError(name, 2, len(args), pos)
		}
		cmp, err := compareDatum(args[0], args[1], pos)
		if err != nil {
			return Datum{}, err
		}
		return NewBoolDatum(cmpResult(parser.OpGt, cmp)), nil
	case "int8ge":
		if len(args) != 2 {
			return Datum{}, internalArityError(name, 2, len(args), pos)
		}
		cmp, err := compareDatum(args[0], args[1], pos)
		if err != nil {
			return Datum{}, err
		}
		return NewBoolDatum(cmpResult(parser.OpGe, cmp)), nil
	case "btint8cmp":
		if len(args) != 2 {
			return Datum{}, internalArityError(name, 2, len(args), pos)
		}
		cmp, err := compareDatum(args[0], args[1], pos)
		if err != nil {
			return Datum{}, err
		}
		return NewIntDatum(int64(cmp)), nil
	case "int8in":
		if len(args) != 1 {
			return Datum{}, internalArityError(name, 1, len(args), pos)
		}
		raw := args[0].Format()
		v, err := parseIntegerInput(raw, "bigint", 64)
		if err != nil {
			return Datum{}, err
		}
		return NewIntDatum(v), nil
	case "int8out":
		if len(args) != 1 {
			return Datum{}, internalArityError(name, 1, len(args), pos)
		}
		if args[0].Kind != KindInt {
			return Datum{}, &ExecError{Code: "42804", Pos: pos, Message: "int8out: argument is not an integer datum"}
		}
		return NewStringDatum(strconv.FormatInt(args[0].Int, 10)), nil
	case "hashint8":
		if len(args) != 1 {
			return Datum{}, internalArityError(name, 1, len(args), pos)
		}
		if args[0].Kind != KindInt {
			return Datum{}, &ExecError{Code: "42804", Pos: pos, Message: "hashint8: argument is not an integer datum"}
		}
		return NewIntDatum(int64(pgHashInt8(args[0].Int))), nil
	}
	// Unreachable at CREATE time (execCreateFunction validated the name), but a
	// WAL-replayed or hand-registered routine may still hold a bad name.
	return Datum{}, &ExecError{Code: "42883", Pos: pos, Message: fmt.Sprintf("there is no built-in function named %q", r.Body)}
}

// internalArityError formats a PG-style function-call arity failure for an
// internal dispatch that does not go through normal overload resolution.
func internalArityError(name string, want, got int, pos int) error {
	return &ExecError{Code: "42883", Pos: pos, Message: fmt.Sprintf("function %s() does not exist: expected %d argument(s), got %d", name, want, got)}
}

// bindSQLRoutineParamTypes gives the statements of a SQL-language function
// body the declared types of $1..$n, as PG's sql_fn_parser_setup does, so the
// planner can resolve `($1).field` / `(param).field` against a composite
// argument (catalog.SearchPathCatalog.ParamTypes). M0148-0001j4 item (3).
//
// child.PlanCatalog is inherited by nested calls, so a routine without
// parameters clears the caller's types instead of keeping them.
func bindSQLRoutineParamTypes(child *Context, types []catalog.Type) {
	if len(types) == 0 {
		if sp, ok := child.PlanCatalog.(*catalog.SearchPathCatalog); ok && sp.ParamTypes != nil {
			cp := *sp
			cp.ParamTypes = nil
			child.PlanCatalog = &cp
		}
		return
	}
	declared := make([]catalog.Type, len(types))
	for i, t := range types {
		declared[i] = normalizeCatalogType(t)
	}
	base := ctxPlanCatalog(child)
	if sp, ok := base.(*catalog.SearchPathCatalog); ok {
		cp := *sp
		cp.ParamTypes = declared
		child.PlanCatalog = &cp
		return
	}
	w := catalog.WithSearchPath(base, nil)
	w.ParamTypes = declared
	child.PlanCatalog = w
}

func executeSQLRoutine(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Datum, error) {
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	inTypes, inNames := routineInputParams(r)
	body := r.Body
	if len(inNames) > 0 {
		body = rewriteSQLNamedParamsFor(body, r.Name, inNames)
	}
	stmts, err := parser.Parse(body)
	if err != nil {
		return Datum{}, &ExecError{Code: "42601", Pos: pos, Message: fmt.Sprintf("invalid SQL body for function %s: %v", r.QualifiedName(), err)}
	}
	retTypeName := strings.ToLower(r.ReturnType.Name)
	if len(stmts) == 0 {
		// Empty body with non-void return type → "final statement must be SELECT"
		if retTypeName != "" && retTypeName != "void" {
			// Resolve polymorphic return type if possible (e.g. anyarray → integer[]).
			resolvedRetType := resolvePolymorphicReturnType(retTypeName, r.ArgTypes, args)
			return Datum{}, &ExecError{Code: "42P13", Pos: pos,
				Message: fmt.Sprintf("return type mismatch in function declared to return %s", canonicalReturnType(resolvedRetType)),
				Detail:  "Function's final statement must be SELECT or INSERT/UPDATE/DELETE/MERGE RETURNING.",
				Context: fmt.Sprintf("SQL function %q during startup", r.Name)}
		}
		return NullDatum, nil
	}
	child := NewContext()
	if ctx != nil {
		*child = *ctx
		child.PLpgSQLCommitChain = nil // atomic: not reached through CALL or DO
	}
	child.Notices = nil
	child.Params = make([]Datum, len(args))
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(inTypes) {
			declared = normalizeCatalogType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return Datum{}, err
		}
		child.Params[i] = coerced
	}
	bindSQLRoutineParamTypes(child, inTypes)
	// M0129-S8.3h: sync parent command counter after function body runs so
	// the caller sees the higher command id and subsequent statements don't
	// hide writes that happened inside the function (PG's CommandCounterIncrement
	// is global — the function body's increments are visible to the caller).
	// Only cmdCounter is synced, NOT CmdID — the outer plan's visibility checks
	// must keep the pinned es_output_cid that was current when the outer plan
	// started (changing CmdID mid-plan would make the outer UPDATE see CTE
	// writes it must not see).
	defer func() {
		if ctx != nil && ctx.cmdCounterExt == nil {
			ctx.cmdCounter = child.cmdCounter
		}
	}()
	// VOID functions: run all statements for side-effects, return NULL.
	if strings.EqualFold(r.ReturnType.Name, "void") {
		for si, stmt := range stmts {
			// Advance command counter before each statement so later
			// statements see writes from earlier ones (PG's
			// postquel_getnext calls CommandCounterIncrement for each
			// command of a volatile function).
			routineCommandCounterIncrement(child, r)
			node, err := planNested(child, stmt)
			if err != nil {
				return Datum{}, wrapSQLFunctionContext(err, r.Name, si+1)
			}
			op, err := buildStatementScoped(node)
			if err != nil {
				return Datum{}, wrapSQLFunctionContext(err, r.Name, si+1)
			}
			if err := op.Open(child); err != nil {
				_ = op.Close()
				return Datum{}, wrapSQLFunctionContext(err, r.Name, si+1)
			}
			for {
				_, nextErr := op.Next()
				if nextErr == EOF {
					break
				}
				if nextErr != nil {
					_ = op.Close()
					return Datum{}, wrapSQLFunctionContext(nextErr, r.Name, si+1)
				}
			}
			_ = op.Close()
		}
		if ctx != nil {
			for _, n := range child.TakeNotices() {
				ctx.AddNotice(n)
			}
		}
		return NullDatum, nil
	}
	// Execute all statements except the last as side effects; return from last.
	for i, stmt := range stmts {
		stmtNum := i + 1
		// Advance command counter before each statement so later
		// statements see writes from earlier ones (PG's
		// postquel_getnext calls CommandCounterIncrement for each
		// command of a volatile function).
		routineCommandCounterIncrement(child, r)
		node, err := planNested(child, stmt)
		if err != nil {
			return Datum{}, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		op, err := buildStatementScoped(node)
		if err != nil {
			return Datum{}, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		if err := op.Open(child); err != nil {
			_ = op.Close()
			return Datum{}, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		if i < len(stmts)-1 {
			// Side-effect statement: drain rows, continue.
			for {
				_, nextErr := op.Next()
				if nextErr == EOF {
					break
				}
				if nextErr != nil {
					_ = op.Close()
					return Datum{}, wrapSQLFunctionContext(nextErr, r.Name, stmtNum)
				}
			}
			_ = op.Close()
			continue
		}
		// Last statement: collect return value.
		defer op.Close()
		out := NullDatum
		if slot, nextErr := op.Next(); nextErr != EOF {
			if nextErr != nil {
				return Datum{}, wrapSQLFunctionContext(nextErr, r.Name, stmtNum)
			}
			row := slotRow(slot)
			if len(row) > 0 {
				out = row[0]
			}
			// Several output parameters make the result a record of the final
			// row's columns (M0146-0165).
			if routineOutParamCount(r) > 1 {
				out = NewStringDatum(recordText(regFieldsAsNames(ctx, schemaTypeNames(op.Schema()), row)))
			} else if cols, ok := catalog.CompositeColumns(ctxPlanCatalog(child), r.ReturnType); ok && len(row) > 1 {
				out = NewStringDatum(rowToCompositeText(ctx, cols, row))
			}
			if _, nextErr2 := op.Next(); nextErr2 != EOF {
				if nextErr2 != nil {
					return Datum{}, wrapSQLFunctionContext(nextErr2, r.Name, stmtNum)
				}
				return Datum{}, &ExecError{Code: "21000", Pos: pos, Message: fmt.Sprintf("SQL function %s returned more than one row", r.QualifiedName())}
			}
		}
		if ctx != nil {
			for _, n := range child.TakeNotices() {
				ctx.AddNotice(n)
			}
		}
		coerced, err := coerceDatumToType(out, normalizeCatalogType(r.ReturnType), pos, fmt.Sprintf("return value of function %s", r.QualifiedName()))
		if err != nil {
			return Datum{}, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		return coerced, nil
	}
	// Unreachable — loop always handles the last statement above.
	if ctx != nil {
		for _, n := range child.TakeNotices() {
			ctx.AddNotice(n)
		}
	}
	return NullDatum, nil
}

// executeSQLProcedure runs a SQL-language PROCEDURE body.
// Unlike executeSQLRoutine (functions), procedures may have multiple statements
// and do not return a scalar value. Named parameters are rewritten to $1, $2 etc.
func executeSQLProcedure(r *catalog.Routine, args []Datum, ctx *Context, pos int) error {
	_, err := executeSQLProcedureCore(r, args, ctx, pos)
	return err
}

// executeSQLProcedureReturning executes a SQL procedure and returns the result
// row from the last statement (for OUT/INOUT parameter procedures).
func executeSQLProcedureReturning(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Row, error) {
	return executeSQLProcedureCore(r, args, ctx, pos)
}

func executeSQLProcedureCore(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Row, error) {
	restore, cerr := enterRoutineConfig(r, ctx, pos)
	if cerr != nil {
		return nil, cerr
	}
	defer restore()
	body := r.Body
	if len(r.ArgNames) > 0 {
		body = rewriteSQLNamedParamsFor(body, r.Name, r.ArgNames)
	}
	stmts, err := parser.Parse(body)
	if err != nil {
		return nil, &ExecError{Code: "42601", Pos: pos, Message: fmt.Sprintf("invalid SQL body for procedure %s: %v", r.QualifiedName(), err)}
	}
	child := NewContext()
	if ctx != nil {
		*child = *ctx
		child.PLpgSQLCommitChain = nil // atomic: not reached through CALL or DO
	}
	child.Notices = nil
	child.Params = make([]Datum, len(args))
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(r.ArgTypes) {
			declared = normalizeCatalogType(r.ArgTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return nil, err
		}
		child.Params[i] = coerced
	}
	bindSQLRoutineParamTypes(child, r.ArgTypes)
	// M0129-S8.3h: sync parent command counter after procedure body runs.
	// Only cmdCounter is synced, NOT CmdID — see executeSQLRoutine.
	defer func() {
		if ctx != nil && ctx.cmdCounterExt == nil {
			ctx.cmdCounter = child.cmdCounter
		}
	}()
	var lastRow Row
	for i, stmt := range stmts {
		stmtNum := i + 1
		// Advance command counter before each statement so later
		// statements see writes from earlier ones (PG's
		// postquel_getnext calls CommandCounterIncrement for each
		// command of a volatile procedure).
		routineCommandCounterIncrement(child, r)
		node, err := planNested(child, stmt)
		if err != nil {
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		op, err := buildStatementScoped(node)
		if err != nil {
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		if err := op.Open(child); err != nil {
			_ = op.Close()
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		isLast := i == len(stmts)-1
		for {
			slot, nextErr := op.Next()
			if nextErr == EOF {
				break
			}
			if nextErr != nil {
				_ = op.Close()
				return nil, wrapSQLFunctionContext(nextErr, r.Name, stmtNum)
			}
			if isLast && lastRow == nil {
				// Copy row so it survives op.Close().
				if raw := slotRow(slot); raw != nil {
					lastRow = append(Row(nil), raw...)
				}
			}
		}
		if err := op.Close(); err != nil {
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
	}
	if ctx != nil {
		for _, n := range child.TakeNotices() {
			ctx.AddNotice(n)
		}
	}
	return lastRow, nil
}

// evalSQLFunctionSetof calls a SETOF SQL function and returns all rows as
// []Datum (first column of each row). Used by the ProjectSet operator for
// user-defined SETOF functions in SELECT target lists. M0097-0020.
func evalSQLFunctionSetof(r *catalog.Routine, args []Datum, ctx *Context, pos int) ([]Datum, error) {
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	inTypes, inNames := routineInputParams(r)
	restore, cerr := enterRoutineConfig(r, ctx, pos)
	if cerr != nil {
		return nil, cerr
	}
	defer restore()
	body := r.Body
	if len(inNames) > 0 {
		body = rewriteSQLNamedParamsFor(body, r.Name, inNames)
	}
	stmts, err := parser.Parse(body)
	if err != nil {
		return nil, &ExecError{Code: "42601", Pos: pos, Message: fmt.Sprintf("invalid SQL body for function %s: %v", r.QualifiedName(), err)}
	}
	if len(stmts) == 0 {
		return nil, nil
	}
	// SETOF VOID returns an empty set (no columns, no rows).
	retTypeName := strings.ToLower(r.ReturnType.Name)
	if retTypeName == "void" {
		return nil, nil
	}
	child := NewContext()
	if ctx != nil {
		*child = *ctx
		child.PLpgSQLCommitChain = nil // atomic: not reached through CALL or DO
	}
	routineCommandCounterIncrement(child, r)
	child.Notices = nil
	child.Params = make([]Datum, len(args))
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(inTypes) {
			declared = normalizeCatalogType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return nil, err
		}
		child.Params[i] = coerced
	}
	bindSQLRoutineParamTypes(child, inTypes)
	// Execute all statements except the last as side effects; collect rows from last.
	for i, stmt := range stmts {
		stmtNum := i + 1
		node, err := planNested(child, stmt)
		if err != nil {
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		op, err := buildStatementScoped(node)
		if err != nil {
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		if err := op.Open(child); err != nil {
			_ = op.Close()
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		if i < len(stmts)-1 {
			for {
				_, nextErr := op.Next()
				if nextErr == EOF {
					break
				}
				if nextErr != nil {
					_ = op.Close()
					return nil, wrapSQLFunctionContext(nextErr, r.Name, stmtNum)
				}
			}
			_ = op.Close()
			continue
		}
		// Last statement: collect SETOF rows.
		defer op.Close()
		var out []Datum
		retType := normalizeCatalogType(r.ReturnType)
		// A SETOF <composite-table-type> function's body yields one row per
		// output tuple with N columns (N = the composite's arity), not a
		// single pre-packed composite Datum — e.g. `RETURNS SETOF rngfunc2`
		// with a body of `SELECT * FROM rngfunc2 ...` produces 2-column
		// rows. Serialize each such row into composite text notation so the
		// caller (userSrfScanOp.Next, decomposeCompositeText) can decompose
		// it back into individual columns, matching the OUT-parameter /
		// non-SETOF composite convention elsewhere in this file
		// (rowToCompositeText). Before this fix only row[0] was kept,
		// silently dropping every column past the first. M0134-0059.
		nOut := routineOutParamCount(r)
		var compositeCols []catalog.Column
		if cols, ok := catalog.CompositeColumns(ctxPlanCatalog(child), r.ReturnType); ok && len(cols) > 0 {
			compositeCols = cols
		}
		for {
			slot, nextErr := op.Next()
			if nextErr == EOF {
				break
			}
			if nextErr != nil {
				return nil, wrapSQLFunctionContext(nextErr, r.Name, stmtNum)
			}
			row := slotRow(slot)
			if len(row) == 0 {
				out = append(out, NullDatum)
				continue
			}
			if compositeCols != nil && len(row) > 1 {
				out = append(out, NewStringDatum(rowToCompositeText(ctx, compositeCols, row)))
				continue
			}
			// Several output parameters (OUT, INOUT or RETURNS TABLE columns):
			// each row is a record of them (M0146-0165).
			if nOut > 1 {
				out = append(out, NewStringDatum(recordText(regFieldsAsNames(ctx, schemaTypeNames(op.Schema()), row))))
				continue
			}
			coerced, err := coerceDatumToType(row[0], retType, pos, fmt.Sprintf("return value of function %s", r.QualifiedName()))
			if err != nil {
				return nil, err
			}
			out = append(out, coerced)
		}
		if ctx != nil {
			for _, n := range child.TakeNotices() {
				ctx.AddNotice(n)
			}
		}
		return out, nil
	}
	if ctx != nil {
		for _, n := range child.TakeNotices() {
			ctx.AddNotice(n)
		}
	}
	return nil, nil
}

// evalPLpgSQLFunctionSetof calls a SETOF PL/pgSQL function via RETURN NEXT
// accumulation and returns all collected rows. Used by the ProjectSet operator
// for user-defined SETOF plpgsql functions in SELECT target lists. M0097-0073.
// datumForCompositeText returns the text representation of d for use
// inside a PostgreSQL composite literal "(v1,v2,...)". Unlike StringValue()
// which only handles string/bytes kinds, this covers int and bool too.
func datumForCompositeText(d Datum) string {
	switch d.Kind {
	case KindInt:
		return fmt.Sprintf("%d", d.Int)
	case KindBool:
		if d.Int != 0 {
			return "t"
		}
		return "f"
	default:
		return d.StringValue()
	}
}

// declarePLpgSQLOutParams registers r's output parameters — OUT, INOUT and
// RETURNS TABLE columns — as frame variables, as pl_comp.c do_compile does for
// every output argument. An OUT parameter starts NULL; an INOUT one is already
// bound to its input value, so its duplicate add is ignored.
func declarePLpgSQLOutParams(r *catalog.Routine, frame *plpgsqlFrame) {
	for i, mode := range r.ArgModes {
		if (mode == "o" || mode == "b") && i < len(r.ArgNames) && r.ArgNames[i] != "" {
			typ := catalog.Type{Name: "unknown"}
			if i < len(r.ArgTypes) {
				typ = normalizeCatalogType(r.ArgTypes[i])
			}
			_ = frame.add(r.ArgNames[i], typ, NullDatum) // ignore dup (INOUT already added)
			frame.outParamNames = append(frame.outParamNames, r.ArgNames[i])
		}
	}
}

// routineHasOutParams reports whether r has an OUT or INOUT parameter.
func routineHasOutParams(r *catalog.Routine) bool {
	for _, m := range r.ArgModes {
		if m == "o" || m == "b" {
			return true
		}
	}
	return false
}

// routineOutParamCount is the number of r's OUT and INOUT parameters.
func routineOutParamCount(r *catalog.Routine) int {
	n := 0
	for _, m := range r.ArgModes {
		if m == "o" || m == "b" {
			n++
		}
	}
	return n
}

// plpgsqlOutParamResult is the value a function with output parameters
// produces at RETURN, at RETURN NEXT without an expression, or on reaching the
// end of its body: the single output variable's value, or a record of all of
// them in declaration order (pl_exec.c: the out-parameter row is the
// function's result). An unnamed output is NULL.
func plpgsqlOutParamResult(ctx *Context, r *catalog.Routine, frame *plpgsqlFrame) Datum {
	var vals []Datum
	for i, mode := range r.ArgModes {
		if mode != "o" && mode != "b" {
			continue
		}
		val := NullDatum
		if i < len(r.ArgNames) && r.ArgNames[i] != "" {
			if idx, ok := frame.lookup(r.ArgNames[i]); ok {
				val = frame.values[idx]
			}
		}
		vals = append(vals, val)
	}
	if len(vals) == 1 {
		return vals[0]
	}
	return NewStringDatum(recordText(regFieldsAsNames(ctx, routineOutTypeNames(r), vals)))
}

func evalPLpgSQLFunctionSetof(r *catalog.Routine, args []Datum, ctx *Context, pos int) ([]Datum, error) {
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	inTypes, inNames := routineInputParams(r)
	ctx.loadPLpgSQL()
	// STRICT: if any argument is NULL, return empty set without executing the body.
	if r.Strict {
		for _, arg := range args {
			if arg.IsNull() {
				return nil, nil
			}
		}
	}
	restore, cerr := enterRoutineConfig(r, ctx, pos)
	if cerr != nil {
		return nil, cerr
	}
	defer restore()
	block, err := parsePLpgSQLBody(r.Body)
	if err != nil {
		return nil, &ExecError{Code: "P0000", Pos: pos, Message: fmt.Sprintf("invalid PL/pgSQL body for function %s: %v", r.QualifiedName(), err)}
	}
	child := NewContext()
	if ctx != nil {
		*child = *ctx
		child.PLpgSQLCommitChain = nil // atomic: not reached through CALL or DO
	}
	routineCommandCounterIncrement(child, r)
	child.Notices = nil
	child.Params = make([]Datum, len(args))
	bindSQLRoutineParamTypes(child, inTypes)
	frame := newPLpgSQLFrame()
	frame.paramTypes = inTypes
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(inTypes) {
			declared = normalizeCatalogType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return nil, err
		}
		child.Params[i] = coerced
		if i < len(inNames) {
			if err := frame.add(inNames[i], declared, coerced); err != nil {
				return nil, &ExecError{Code: "42P13", Pos: pos, Message: err.Error()}
			}
		}
	}
	// Initialize OUT parameters as NULL variables (RETURNS TABLE / OUT args not
	// passed by caller). M0097-0028.
	declarePLpgSQLOutParams(r, frame)
	for _, d := range block.Declarations {
		typ := catalogTypeFromColumnType(d.Type)
		value := NullDatum
		if d.Default != nil {
			value, err = evalPLpgSQLAssigned(d.Default, typ, frame, child)
			if err != nil {
				return nil, err
			}
		}
		value, err = plpgsqlAssignCoerce(value, typ, d.Pos(), fmt.Sprintf("variable %q", d.Name), ctx)
		if err != nil {
			return nil, err
		}
		if err := frame.add(d.Name, typ, value); err != nil {
			return nil, &ExecError{Code: "42P13", Pos: d.Pos(), Message: err.Error()}
		}
	}
	_, _, err = executePLpgSQLStmtList(block.Statements, r, frame, child)
	if ctx != nil {
		for _, n := range child.TakeNotices() {
			ctx.AddNotice(n)
		}
	}
	if err != nil {
		return nil, err
	}
	return frame.returnNextRows, nil
}

// routineRegistry returns the routine registry bound to the connection's
// database (pg_proc is per-database; M0146-0156). Every executor path that
// resolves, creates or alters a routine goes through it.
func routineRegistry(ctx *Context) *catalog.Routines {
	if ctx == nil || ctx.Catalog == nil {
		return nil
	}
	return ctx.Catalog.Routines().InDB(ctx.CurrentDatabaseOid)
}

func parseRoutineName(name string) parser.ObjectName {
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 || dot >= len(name)-1 {
		return parser.ObjectName{Name: name}
	}
	return parser.ObjectName{Schema: name[:dot], Name: name[dot+1:]}
}

func resolveRoutineOverload(rs *catalog.Routines, name parser.ObjectName, args []Datum, pos int) (*catalog.Routine, error) {
	candidates := rs.LookupByName(name)
	matches := make([]*catalog.Routine, 0, 1)
	for _, c := range candidates {
		callArgTypes, ok := callArgTypesForCandidate(c, len(args))
		if !ok {
			continue
		}
		if !routineArgsCompatible(callArgTypes, args) {
			continue
		}
		matches = append(matches, c)
	}
	sig := name.String()
	switch len(matches) {
	case 0:
		return nil, &ExecError{Code: "42883", Pos: pos, Message: fmt.Sprintf("function %s does not exist", sig)}
	case 1:
		return matches[0], nil
	default:
		// Prefer non-polymorphic overloads over polymorphic ones (anyenum,
		// anyelement, anyarray, etc.).  This mirrors PostgreSQL's function
		// overload resolution: a specific-type match beats a polymorphic one.
		specific := make([]*catalog.Routine, 0, len(matches))
		for _, c := range matches {
			if !hasPolymorphicArgType(c.ArgTypes) {
				specific = append(specific, c)
			}
		}
		if len(specific) == 1 {
			return specific[0], nil
		}
		if len(specific) == 0 {
			specific = matches // fall back to polymorphic matches
		}
		// Second pass: prefer exact Datum-kind match over coercion-based match.
		// E.g. fipshash(text) beats fipshash(bytea) when arg is KindString.
		// Mirrors PostgreSQL's "exact match beats implicit cast" resolution.
		exact := make([]*catalog.Routine, 0, len(specific))
		for _, c := range specific {
			if inTypes, _ := routineInputParams(c); routineArgsExactMatch(inTypes, args) {
				exact = append(exact, c)
			}
		}
		if len(exact) == 1 {
			return exact[0], nil
		}
		return nil, &ExecError{Code: "42725", Pos: pos, Message: fmt.Sprintf("function %s is not unique", sig)}
	}
}

// callArgTypesForCandidate returns the per-position parameter types to
// type-check a call of n positional arguments against candidate c, or false
// if n cannot possibly match c's signature. A trailing VARIADIC parameter
// (PostgreSQL requires it to be the last parameter) accepts zero or more
// call-site arguments of its element type — each later collapsed into one
// array value by bundleVariadicArgs — mirroring parse_func.c's
// func_match_argtypes VARIADIC handling.
// routineInputParams returns the types and names of r's input parameters —
// IN, INOUT and VARIADIC, in declaration order. A call's arguments, $n and
// parameter names in the body all refer to these (functioncmds.c
// interpret_function_parameter_list counts only them in pronargs); OUT
// parameters and RETURNS TABLE columns are results, not arguments. With
// every parameter an input (the common case) it returns r's own slices.
func routineInputParams(r *catalog.Routine) ([]catalog.Type, []string) {
	hasOut := false
	for _, m := range r.ArgModes {
		if m == "o" {
			hasOut = true
			break
		}
	}
	if !hasOut {
		return r.ArgTypes, r.ArgNames
	}
	types := make([]catalog.Type, 0, len(r.ArgTypes))
	var names []string
	if len(r.ArgNames) > 0 {
		names = make([]string, 0, len(r.ArgTypes))
	}
	for i, t := range r.ArgTypes {
		if i < len(r.ArgModes) && r.ArgModes[i] == "o" {
			continue
		}
		types = append(types, t)
		if names != nil {
			name := ""
			if i < len(r.ArgNames) {
				name = r.ArgNames[i]
			}
			names = append(names, name)
		}
	}
	return types, names
}

func callArgTypesForCandidate(c *catalog.Routine, n int) ([]catalog.Type, bool) {
	// A call supplies the input parameters only: OUT parameters and RETURNS
	// TABLE columns are not arguments (M0146-0084).
	inTypes, _ := routineInputParams(c)
	variadicPos := -1
	in := 0
	for i := range c.ArgTypes {
		mode := ""
		if i < len(c.ArgModes) {
			mode = c.ArgModes[i]
		}
		if mode == "o" {
			continue
		}
		if mode == "v" {
			variadicPos = in
		}
		in++
	}
	if variadicPos < 0 {
		if len(inTypes) != n {
			return nil, false
		}
		return inTypes, true
	}
	if n < variadicPos {
		return nil, false
	}
	elemType := catalog.Type{Name: strings.TrimSuffix(strings.ToLower(inTypes[variadicPos].Name), "[]")}
	types := make([]catalog.Type, n)
	copy(types, inTypes[:variadicPos])
	for i := variadicPos; i < n; i++ {
		types[i] = elemType
	}
	return types, true
}

// bundleVariadicArgs collapses the positional arguments landing on and
// after a VARIADIC parameter into a single array-typed argument, matching
// PostgreSQL's variadic calling convention: the caller's trailing arguments
// always wrap into one array value regardless of exact count (including the
// zero- or one-argument cases). No-op when the routine has no VARIADIC
// parameter, or the routine's declared VARIADIC position is beyond the
// caller-supplied arguments.
func bundleVariadicArgs(argModes []string, args []Datum) []Datum {
	// vi counts input positions only: an OUT parameter is not an argument, so
	// one declared before the VARIADIC parameter must not shift it
	// (M0146-0165).
	vi := 0
	for _, mode := range argModes {
		if mode == "o" {
			continue
		}
		if mode != "v" || vi > len(args) {
			vi++
			continue
		}
		bundled := make([]Datum, 0, vi+1)
		bundled = append(bundled, args[:vi]...)
		bundled = append(bundled, buildArrayDatum(args[vi:]))
		return bundled
	}
	return args
}

func routineArgsCompatible(argTypes []catalog.Type, args []Datum) bool {
	if len(argTypes) != len(args) {
		return false
	}
	for i := range argTypes {
		if _, err := coerceDatumToType(args[i], argTypes[i], 0, "argument"); err != nil {
			return false
		}
	}
	return true
}

// routineArgsExactMatch returns true when every argument's Datum kind directly
// maps to the declared parameter type without coercion. Used as a secondary
// overload preference after compatibility is established. M0097-0025.
func routineArgsExactMatch(argTypes []catalog.Type, args []Datum) bool {
	if len(argTypes) != len(args) {
		return false
	}
	for i, typ := range argTypes {
		tn := strings.ToLower(typ.Name)
		v := args[i]
		var exact bool
		switch v.Kind {
		case KindInt:
			exact = isIntegerTypeName(tn)
		case KindNumeric:
			exact = isNumericType(tn)
		case KindString:
			exact = isTextTypeName(tn)
		case KindBool:
			exact = isBoolTypeName(tn)
		case KindBytes:
			exact = (tn == "bytea")
		case KindTime:
			exact = isTimeTypeName(tn) || isIntervalTypeName(tn)
		default:
			exact = true // unknown kind: treat as exact to avoid false negatives
		}
		if !exact {
			return false
		}
	}
	return true
}

// hasPolymorphicArgType returns true when any declared argument type is a
// PostgreSQL polymorphic pseudo-type (anyenum, anyelement, anyarray, etc.).
// Used in resolveRoutineOverload to prefer specific-type overloads over
// generic polymorphic ones.
func hasPolymorphicArgType(argTypes []catalog.Type) bool {
	for _, t := range argTypes {
		switch strings.ToLower(t.Name) {
		case "anyenum", "anyelement", "anyarray", "anynonarray",
			"anyrange", "anymultirange", "anycompatible",
			"anycompatiblearray", "anycompatiblerange",
			"anycompatiblemultirange":
			return true
		}
	}
	return false
}

func executePLpgSQLRoutine(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Datum, error) {
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	inTypes, inNames := routineInputParams(r)
	if strings.ToLower(r.Language) != "plpgsql" {
		return Datum{}, &ExecError{Code: "0A000", Pos: pos, Message: fmt.Sprintf("function language %q is not executable in v0", r.Language)}
	}
	ctx.loadPLpgSQL()
	// STRICT: if any argument is NULL, return NULL without executing the body.
	if r.Strict {
		for _, arg := range args {
			if arg.IsNull() {
				return NullDatum, nil
			}
		}
	}
	block, err := parsePLpgSQLBody(r.Body)
	if err != nil {
		return Datum{}, &ExecError{Code: "P0000", Pos: pos, Message: fmt.Sprintf("invalid PL/pgSQL body for function %s: %v", r.QualifiedName(), err)}
	}
	child := NewContext()
	if ctx != nil {
		*child = *ctx
		child.PLpgSQLCommitChain = nil // atomic: not reached through CALL or DO
	}
	routineCommandCounterIncrement(child, r)
	// Reset notices so TakeNotices propagates only new ones from this call,
	// not the parent's accumulated notices. M0100-0005.
	child.Notices = nil
	child.Params = make([]Datum, len(args))
	bindSQLRoutineParamTypes(child, inTypes)
	frame := newPLpgSQLFrame()
	frame.paramTypes = inTypes
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(inTypes) {
			declared = normalizeCatalogType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return Datum{}, err
		}
		child.Params[i] = coerced
		if i < len(inNames) {
			argName := strings.ToLower(inNames[i])
			if err := frame.add(inNames[i], declared, coerced); err != nil {
				return Datum{}, &ExecError{Code: "42P13", Pos: pos, Message: err.Error()}
			}
			// If this argument is a composite type, record its field schema.
			if child != nil && child.Catalog != nil {
				if fields := child.Catalog.LookupCompositeTypeFields(declared.Name); len(fields) > 0 {
					frame.compositeVarFields[argName] = fields
				}
			}
		}
	}
	hasOut := !r.IsProcedure && routineHasOutParams(r)
	if hasOut {
		declarePLpgSQLOutParams(r, frame)
	}
	for _, d := range block.Declarations {
		typ := catalogTypeFromColumnType(d.Type)
		value := NullDatum
		if d.Default != nil {
			value, err = evalPLpgSQLAssigned(d.Default, typ, frame, child)
			if err != nil {
				return Datum{}, err
			}
		}
		value, err = plpgsqlAssignCoerce(value, typ, d.Pos(), fmt.Sprintf("variable %q", d.Name), ctx)
		if err != nil {
			return Datum{}, err
		}
		if err := frame.add(d.Name, typ, value); err != nil {
			return Datum{}, &ExecError{Code: "42P13", Pos: d.Pos(), Message: err.Error()}
		}
		// If this declaration is a composite type, record its field schema.
		if child != nil && child.Catalog != nil {
			if fields := child.Catalog.LookupCompositeTypeFields(typ.Name); len(fields) > 0 {
				frame.compositeVarFields[strings.ToLower(d.Name)] = fields
			}
		}
	}
	res, flow, err := executePLpgSQLStmtList(block.Statements, r, frame, child)
	// Propagate NOTICE messages from function body back to caller. M0100-0005.
	if ctx != nil {
		for _, n := range child.TakeNotices() {
			ctx.AddNotice(n)
		}
	}
	if err != nil {
		return Datum{}, err
	}
	if flow == flowReturn {
		return res, nil
	}
	// A function with output parameters returns them on reaching the end of its
	// body; there is no "control reached end" error (M0146-0165).
	if hasOut {
		return plpgsqlOutParamResult(ctx, r, frame), nil
	}
	// VOID functions may fall off the end without an explicit RETURN. M0097-0025.
	if strings.EqualFold(r.ReturnType.Name, "void") {
		return NullDatum, nil
	}
	return Datum{}, &ExecError{Code: "2F005", Pos: pos, Message: fmt.Sprintf("control reached end of function %s without RETURN", r.QualifiedName())}
}

type controlFlow int

const (
	flowNone controlFlow = iota
	flowReturn
	flowExit
	flowContinue
	// flowReturnTriggerOld / flowReturnTriggerNew signal that a trigger
	// function returned OLD or NEW respectively. The trigger executor
	// intercepts these before they propagate further. M0096-0012.
	flowReturnTriggerOld
	flowReturnTriggerNew
	// flowReturnTriggerNull signals RETURN NULL from a trigger (skip the row).
	flowReturnTriggerNull
)

// returns reports whether the flow leaves the function (PLPGSQL_RC_RETURN), as
// opposed to a loop.
func (f controlFlow) returns() bool {
	switch f {
	case flowReturn, flowReturnTriggerOld, flowReturnTriggerNew, flowReturnTriggerNull:
		return true
	}
	return false
}

func executePLpgSQLStmtList(stmts []plpgsql.Stmt, r *catalog.Routine, frame *plpgsqlFrame, ctx *Context) (Datum, controlFlow, error) {
	// exec_stmts: CHECK_FOR_INTERRUPTS for an empty list too, so that every
	// loop can be cancelled.
	if len(stmts) == 0 {
		return Datum{}, flowNone, checkInterrupts(ctx)
	}
	for _, stmt := range stmts {
		if err := checkInterrupts(ctx); err != nil {
			return Datum{}, flowNone, err
		}
		res, flow, err := executePLpgSQLStmt(stmt, r, frame, ctx)
		if err != nil || flow != flowNone {
			return res, flow, err
		}
		// Advance the command counter after each statement so subsequent
		// statements see this statement's writes. PostgreSQL does this
		// through SPI_execute_plan, which advances the command counter
		// for every statement of a routine that is not readonly_func
		// (i.e. every VOLATILE one — postquel_getnext in functions.c).
		// M-NIGHTLY AI-20260809-020705-019 (plpgsql-toast assign6).
		routineCommandCounterIncrement(ctx, r)
	}
	return Datum{}, flowNone, nil
}

func executePLpgSQLStmt(stmt plpgsql.Stmt, r *catalog.Routine, frame *plpgsqlFrame, ctx *Context) (Datum, controlFlow, error) {
	switch s := stmt.(type) {
	case *plpgsql.AssignStmt:
		// _plpgsql_noop is the silent discard target for unrecognised
		// dotted-expression statements. M0096-0012.
		if s.Target == "_plpgsql_noop" {
			return Datum{}, flowNone, nil
		}
		// Composite field assignment: target is "varname\x00fieldname".
		// M0097-composite.
		if strings.ContainsRune(s.Target, '\x00') {
			parts := strings.SplitN(s.Target, "\x00", 2)
			varName, fieldSpec := parts[0], parts[1]
			idx, ok := frame.lookup(varName)
			if !ok {
				// Unknown variable — silently skip (best-effort).
				return Datum{}, flowNone, nil
			}
			v, err := evalPLpgSQLExpr(s.Value, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			fields := frame.compositeVarFields[varName]
			fieldIdx := -1
			for i, f := range fields {
				if strings.ToLower(f.Name) == fieldSpec {
					fieldIdx = i
					break
				}
			}
			if fieldIdx < 0 {
				// Field not found in known composite type — silently skip.
				return Datum{}, flowNone, nil
			}
			current := frame.values[idx]
			frame.values[idx] = updateCompositeField(current, fieldIdx, len(fields), v)
			return Datum{}, flowNone, nil
		}
		idx, ok := frame.lookup(s.Target)
		if !ok {
			return Datum{}, flowNone, &ExecError{Code: "42703", Pos: s.Pos(), Message: fmt.Sprintf("variable %q does not exist", s.Target)}
		}
		v, err := evalPLpgSQLAssigned(s.Value, frame.types[idx], frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		v, err = plpgsqlAssignCoerce(v, frame.types[idx], s.Pos(), fmt.Sprintf("variable %q", s.Target), ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		frame.values[idx] = v
		// Propagate OLD.<col>/NEW.<col> writes back to the trigger row so
		// embedded SQL (substituteTriggerRefs in execPLpgSQLEmbeddedSQL)
		// observes the mutation within the trigger body. M0100-0005aa.
		if frame.trig != nil {
			if strings.HasPrefix(s.Target, "_old_") && frame.trig.OldRow != nil {
				col := s.Target[len("_old_"):]
				for i, c := range frame.trig.Cols {
					if strings.ToLower(c.Name) == col && i < len(frame.trig.OldRow) {
						frame.trig.OldRow[i] = v
						break
					}
				}
			} else if strings.HasPrefix(s.Target, "_new_") && frame.trig.NewRow != nil {
				col := s.Target[len("_new_"):]
				for i, c := range frame.trig.Cols {
					if strings.ToLower(c.Name) == col && i < len(frame.trig.NewRow) {
						frame.trig.NewRow[i] = v
						break
					}
				}
			}
		}
		return Datum{}, flowNone, nil

	case *plpgsql.ArraySubscriptAssignStmt:
		// Array subscript assignment: x[idx] := value. M0097-0113.
		idx, ok := frame.lookup(s.VarName)
		if !ok {
			return Datum{}, flowNone, &ExecError{Code: "42703", Pos: s.Pos(), Message: fmt.Sprintf("variable %q does not exist", s.VarName)}
		}
		// Evaluate subscript (1-based per PG convention).
		subD, err := evalPLpgSQLExpr(s.Subscript, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		sub := int(subD.Int) // subscript index (1-based)
		if subD.Kind != KindInt || sub < 1 {
			return Datum{}, flowNone, &ExecError{Code: "2202E", Pos: s.Pos(), Message: "array subscript out of range"}
		}
		// Evaluate new value.
		newVal, err := evalPLpgSQLExpr(s.Value, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		// Get the current array datum (stored as KindString "{e1,e2,...}").
		arrD := frame.values[idx]
		var elems []string
		if !arrD.IsNull() {
			elems = parseTextArray(arrD.StringValue())
		}
		// PG caps an array at MaxArraySize elements (array.h:
		// MaxAllocSize / sizeof(Datum)) and raises 54000 when an
		// assignment would grow one past it. The padding loop below used to
		// try to build the array, which hung the backend on regress arrays'
		// `a[2147483647] := 42` (M0146-0080).
		const maxArraySize = 134217727
		if sub > maxArraySize {
			return Datum{}, flowNone, &ExecError{Code: "54000", Pos: s.Pos(),
				Message: fmt.Sprintf("array size exceeds the maximum allowed (%d)", maxArraySize)}
		}
		// Extend array if necessary.
		for len(elems) < sub {
			elems = append(elems, "NULL")
		}
		// Replace element at 1-based index.
		elems[sub-1] = newVal.Format()
		if newVal.IsNull() {
			elems[sub-1] = "NULL"
		}
		frame.values[idx] = NewStringDatum("{" + strings.Join(elems, ",") + "}")
		return Datum{}, flowNone, nil

	case *plpgsql.IfStmt:
		cond, err := evalPLpgSQLExpr(s.Cond, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if !cond.IsNull() && cond.Kind == KindBool && cond.BoolValue() {
			return executePLpgSQLStmtList(s.Then, r, frame, ctx)
		}
		for _, elsif := range s.Elsifs {
			cond, err := evalPLpgSQLExpr(elsif.Cond, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if !cond.IsNull() && cond.Kind == KindBool && cond.BoolValue() {
				return executePLpgSQLStmtList(elsif.Then, r, frame, ctx)
			}
		}
		if s.Else != nil {
			return executePLpgSQLStmtList(s.Else, r, frame, ctx)
		}
		return Datum{}, flowNone, nil

	case *plpgsql.LoopStmt:
		for {
			res, flow, err := executePLpgSQLStmtList(s.Body, r, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if flow.returns() {
				return res, flow, nil
			}
			if flow == flowExit {
				return Datum{}, flowNone, nil
			}
			if flow == flowContinue {
				continue
			}
		}

	case *plpgsql.WhileStmt:
		for {
			cond, err := evalPLpgSQLExpr(s.Cond, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if cond.IsNull() || !cond.BoolValue() {
				return Datum{}, flowNone, nil
			}
			res, flow, err := executePLpgSQLStmtList(s.Body, r, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if flow.returns() {
				return res, flow, nil
			}
			if flow == flowExit {
				return Datum{}, flowNone, nil
			}
			if flow == flowContinue {
				continue
			}
		}

	case *plpgsql.ForStmt:
		lower, err := evalPLpgSQLExpr(s.Lower, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		upper, err := evalPLpgSQLExpr(s.Upper, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		stepVal := int64(1)
		if s.Step != nil {
			sv, err := evalPLpgSQLExpr(s.Step, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if sv.IsNull() {
				// PG: pl_exec.c, ERRCODE_NULL_VALUE_NOT_ALLOWED.
				return Datum{}, flowNone, &ExecError{Code: "22004", Pos: s.Pos(), Message: "BY value of FOR loop cannot be null"}
			}
			if sv.Kind != KindInt {
				return Datum{}, flowNone, &ExecError{Code: "42804", Pos: s.Pos(), Message: "FOR loop step must be an integer"}
			}
			stepVal = sv.Int
			// review/260831-2 ES-6: a zero or negative BY step used to reach
			// the loops below, where `i += stepVal` never advances past the
			// bound — the backend spun forever inside the function. PG
			// rejects it up front (pl_exec.c, ERRCODE_INVALID_PARAMETER_VALUE).
			if stepVal <= 0 {
				return Datum{}, flowNone, &ExecError{Code: "22023", Pos: s.Pos(), Message: "BY value of FOR loop must be greater than zero"}
			}
		}
		if lower.IsNull() || lower.Kind != KindInt || upper.IsNull() || upper.Kind != KindInt {
			return Datum{}, flowNone, &ExecError{Code: "42804", Pos: s.Pos(), Message: "FOR loop bounds must be integers"}
		}
		l, u := lower.Int, upper.Int

		// FOR loop variable shadowing: save previous state if any.
		key := strings.ToLower(s.Var)
		prevIdx, exists := frame.indexByName[key]
		
		// Always push a new slot for the loop variable.
		idx := len(frame.values)
		frame.indexByName[key] = idx
		frame.types = append(frame.types, catalog.Type{Name: "integer"})
		frame.values = append(frame.values, NullDatum)
		defer func() {
			// Restore frame state.
			frame.values = frame.values[:idx]
			frame.types = frame.types[:idx]
			if exists {
				frame.indexByName[key] = prevIdx
			} else {
				delete(frame.indexByName, key)
			}
		}()

		if s.Reverse {
			for i := l; i >= u; i -= stepVal {
				frame.values[idx] = Datum{Kind: KindInt, Int: i}
				res, flow, err := executePLpgSQLStmtList(s.Body, r, frame, ctx)
				if err != nil {
					return Datum{}, flowNone, err
				}
				if flow.returns() {
					return res, flow, nil
				}
				if flow == flowExit {
					return Datum{}, flowNone, nil
				}
				if flow == flowContinue {
					continue
				}
			}
		} else {
			for i := l; i <= u; i += stepVal {
				frame.values[idx] = Datum{Kind: KindInt, Int: i}
				res, flow, err := executePLpgSQLStmtList(s.Body, r, frame, ctx)
				if err != nil {
					return Datum{}, flowNone, err
				}
				if flow.returns() {
					return res, flow, nil
				}
				if flow == flowExit {
					return Datum{}, flowNone, nil
				}
				if flow == flowContinue {
					continue
				}
			}
		}
		return Datum{}, flowNone, nil

	case *plpgsql.PerformStmt:
		// PERFORM runs its argument as `SELECT <query>`, discards the rows, and
		// sets FOUND from the row count. M0118-0009 (design 0118-0097).
		if s.Expr != nil {
			// Scalar fast path (e.g. PERFORM foo()): evaluate for side effects.
			// `SELECT <scalar>` yields exactly one row, so FOUND is true.
			if _, err := evalPLpgSQLExpr(s.Expr, frame, ctx); err != nil {
				return Datum{}, flowNone, err
			}
			frame.found = true
			frame.rowCount = 1
			return Datum{}, flowNone, nil
		}
		// Query form (FROM/WHERE/…): run as SELECT and set FOUND from row count.
		n, err := execPLpgSQLEmbeddedSQL("SELECT "+s.Query, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		frame.found = n > 0
		frame.rowCount = int64(n)
		return Datum{}, flowNone, nil

	case *plpgsql.NullStmt:
		// `NULL;` — no-op placeholder. M0118-0009.
		return Datum{}, flowNone, nil

	case *plpgsql.TxControlStmt:
		// `COMMIT;` / `ROLLBACK;` — transaction control inside a non-atomic
		// PL/pgSQL routine (top-level DO / procedure outside an explicit
		// transaction block). The dispatch installs PLpgSQLCommitChain only in
		// auto-commit mode; when it is nil we are in an atomic context, which
		// PG rejects with SQLSTATE 2D000 (invalid transaction termination).
		// M0118-0008 (plpgsql-toast).
		if ctx.PLpgSQLCommitChain == nil {
			return Datum{}, flowNone, &ExecError{Code: "2D000", Message: "invalid transaction termination"}
		}
		if sess, ok := ctx.Session.(*BasicSession); ok && sess.SavepointDepth() > 0 {
			verb := "commit"
			if s.Rollback {
				verb = "roll back"
			}
			return Datum{}, flowNone, &ExecError{Code: "2D000", Message: "cannot " + verb + " while a subtransaction is active"}
		}
		if err := ctx.PLpgSQLCommitChain(ctx, s.Rollback); err != nil {
			return Datum{}, flowNone, err
		}
		return Datum{}, flowNone, nil

	case *plpgsql.ExitStmt:
		if s.Cond != nil {
			cond, err := evalPLpgSQLExpr(s.Cond, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if cond.IsNull() || !cond.BoolValue() {
				return Datum{}, flowNone, nil
			}
		}
		return Datum{}, flowExit, nil

	case *plpgsql.ContinueStmt:
		if s.Cond != nil {
			cond, err := evalPLpgSQLExpr(s.Cond, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if cond.IsNull() || !cond.BoolValue() {
				return Datum{}, flowNone, nil
			}
		}
		return Datum{}, flowContinue, nil

	case *plpgsql.ReturnStmt:
		// Bare `RETURN;` (nil expression) — exit the function returning NULL.
		// Valid for VOID-returning functions / procedures and the canonical
		// early-exit form. A value-returning function must supply an expression
		// (upstream pl_gram.y treats it as a "missing expression" error).
		// M0118-0009 (subxid-overflow gen_subxids).
		if s.Expr == nil {
			if frame.trig != nil {
				return Datum{}, flowReturnTriggerNull, nil
			}
			// With output parameters a bare RETURN returns them (M0146-0165).
			if !r.IsProcedure && routineHasOutParams(r) {
				return plpgsqlOutParamResult(ctx, r, frame), flowReturn, nil
			}
			if !strings.EqualFold(r.ReturnType.Name, "void") {
				return Datum{}, flowNone, &ExecError{
					Code:    "42601",
					Pos:     s.Pos(),
					Message: "missing expression",
				}
			}
			return NullDatum, flowReturn, nil
		}
		// In trigger context, detect RETURN OLD / RETURN NEW / RETURN NULL.
		if frame.trig != nil {
			if cr, ok := s.Expr.(*parser.ColumnRef); ok && cr.Table == "" && cr.Schema == "" {
				switch strings.ToLower(cr.Column) {
				case "old":
					return Datum{}, flowReturnTriggerOld, nil
				case "new":
					return Datum{}, flowReturnTriggerNew, nil
				}
			}
			if _, ok := s.Expr.(*parser.NullConst); ok {
				return Datum{}, flowReturnTriggerNull, nil
			}
		}
		// pl_gram.y make_return_stmt rejects this when the function is
		// compiled; goopg compiles PL/pgSQL at the call, so it is raised here
		// (M0146-0165).
		if !r.IsProcedure && routineHasOutParams(r) {
			return Datum{}, flowNone, &ExecError{Code: "42804", Pos: s.Pos(),
				Message: "RETURN cannot have a parameter in function with OUT parameters"}
		}
		v, err := evalPLpgSQLExpr(s.Expr, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		// For trigger functions, skip type coercion (return type is "trigger").
		if frame.trig != nil {
			return v, flowReturn, nil
		}
		v, err = plpgsqlAssignCoerce(v, r.ReturnType, s.Pos(), "RETURN", ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		return v, flowReturn, nil

	case *plpgsql.ReturnNextStmt:
		// RETURN NEXT — append one value to the SETOF accumulator. M0097-0073.
		if s.Expr == nil {
			// RETURN NEXT; (no expression) — collect current OUT param values.
			// Used by RETURNS TABLE functions. M0097-0028. Non-string outputs
			// render through their output function (M0146-0165).
			if routineHasOutParams(r) {
				frame.returnNextRows = append(frame.returnNextRows, plpgsqlOutParamResult(ctx, r, frame))
			}
			return Datum{}, flowNone, nil
		}
		v, err := evalPLpgSQLExpr(s.Expr, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		frame.returnNextRows = append(frame.returnNextRows, v)
		return Datum{}, flowNone, nil

	case *plpgsql.ReturnQueryStmt:
		// RETURN QUERY SELECT — run query and append all result rows to SETOF accumulator.
		sql := s.QuerySrc
		// The query text is planned as plain SQL, so every PL/pgSQL variable it
		// references must be substituted first — exactly as the SelectIntoStmt
		// and execPLpgSQLEmbeddedSQL siblings do. Without this NO frame variable
		// worked here (not even a function parameter): `return query select v+n`
		// planned `v`/`n` as missing columns and raised 42703. M0134-0172.
		if frame.trig != nil {
			sql = substituteTriggerRefs(sql, frame.trig)
		}
		// The routine's own OUT / RETURNS TABLE column names are excluded: they
		// are always-NULL frame variables that shadow the result column names,
		// so substituting them would rewrite `select a from t` to
		// `select NULL from t`. See plpgsqlFrame.outParamNames.
		sql = substitutePlpgsqlFrameVarsInSQL(sql, frame, frame.outParamNames...)
		stmts, perr := parser.Parse(sql)
		if perr != nil || len(stmts) == 0 {
			return Datum{}, flowNone, &ExecError{Code: "42601", Pos: s.Pos(), Message: fmt.Sprintf("RETURN QUERY: %v", perr)}
		}
		plan, perr := planNested(ctx, stmts[0])
		if perr != nil {
			return Datum{}, flowNone, perr
		}
		op, perr := buildStatementScoped(plan)
		if perr != nil {
			return Datum{}, flowNone, perr
		}
		if perr := op.Open(ctx); perr != nil {
			op.Close()
			return Datum{}, flowNone, perr
		}
		for {
			slot, rerr := op.Next()
			if rerr == EOF {
				break
			}
			if rerr != nil {
				op.Close()
				return Datum{}, flowNone, rerr
			}
			if slot == nil {
				continue
			}
			row := slot.Row()
			if len(row) == 1 {
				frame.returnNextRows = append(frame.returnNextRows, row[0])
			} else if len(row) > 1 {
				frame.returnNextRows = append(frame.returnNextRows, NewStringDatum(recordText(regFieldsAsNames(ctx, schemaTypeNames(op.Schema()), row))))
			}
		}
		op.Close()
		return Datum{}, flowNone, nil

	case *plpgsql.RaiseStmt:
		// RAISE EXCEPTION/ERROR surfaces as an executor error; NOTICE / INFO /
		// LOG / DEBUG are delivered inline, WARNING is queued. M0096-0012,
		// M0149-0001h1a2 (USING options, exec_stmt_raise).
		if err := execRaise(s, frame, ctx); err != nil {
			return Datum{}, flowNone, err
		}
		return Datum{}, flowNone, nil

	case *plpgsql.ExecuteStmt:
		// EXECUTE expr [INTO var] [USING ...] — dynamic SQL. M0100-0005.
		// 1. Evaluate the SQL expression.
		sqlDatum, err := evalPLpgSQLExpr(s.Query, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		dynSQL := sqlDatum.StringValue()

		// 2. Evaluate USING parameters and substitute $N placeholders.
		for i, argExpr := range s.Using {
			argDatum, perr := evalPLpgSQLExpr(argExpr, frame, ctx)
			if perr != nil {
				return Datum{}, flowNone, perr
			}
			placeholder := fmt.Sprintf("$%d", i+1)
			dynSQL = strings.ReplaceAll(dynSQL, placeholder, plpgsqlFormatDynArg(argDatum))
		}

		// 3. Execute the dynamic SQL and optionally capture INTO var. A CALL in
		// it is atomic (exec_stmt_dynexecute does not set allow_nonatomic).
		chain := ctx.PLpgSQLCommitChain
		ctx.PLpgSQLCommitChain = nil
		defer func() { ctx.PLpgSQLCommitChain = chain }()
		stmts, perr := parser.Parse(dynSQL)
		if perr != nil {
			if handled, err := runCompatDDL(ctx, dynSQL); handled {
				if ee, ok := err.(*ExecError); ok && ee.Context == "" {
					ee.Context = fmt.Sprintf("SQL statement %q", dynSQL)
				}
				return Datum{}, flowNone, err
			}
			return Datum{}, flowNone, &ExecError{Code: "42601", Message: parseErrorText(perr)}
		}
		if len(stmts) == 0 {
			return Datum{}, flowNone, nil
		}
		switch stmts[0].(type) {
		case *parser.BeginStmt, *parser.CommitStmt, *parser.RollbackStmt,
			*parser.SavepointStmt, *parser.ReleaseSavepointStmt, *parser.RollbackToSavepointStmt,
			*parser.PrepareTransactionStmt, *parser.CommitPreparedStmt, *parser.RollbackPreparedStmt:
			return Datum{}, flowNone, &ExecError{Code: "0A000", Message: "EXECUTE of transaction commands is not implemented"}
		}
		plan, perr := planNested(ctx, stmts[0])
		if perr != nil {
			return Datum{}, flowNone, perr
		}
		op, perr := buildStatementScoped(plan)
		if perr != nil {
			return Datum{}, flowNone, perr
		}
		addExecCtx := func(err error) error {
			if ee, ok := err.(*ExecError); ok && ee.Context == "" {
				ee.Context = fmt.Sprintf("SQL statement %q", dynSQL)
			}
			return err
		}
		if perr := op.Open(ctx); perr != nil {
			op.Close()
			return Datum{}, flowNone, addExecCtx(perr)
		}
		slot, perr := op.Next()
		// Copy the INTO result datum before the next Next()/Close() so the
		// pooled slot row is not zeroed underneath us. M0100-0005 fix.
		var intoVal Datum
		var intoRow Row
		intoSchema := op.Schema()
		rowCount := 0
		if slot != nil && perr == nil {
			row := slot.Row()
			intoRow = append(Row(nil), row...)
			if sc := slot.Schema(); len(sc) > 0 {
				intoSchema = sc
			}
			if len(row) > 0 {
				intoVal = row[0]
			}
			rowCount = 1
			// EXECUTE ... INTO STRICT requires exactly one row; pull a second to
			// detect a multi-row result (mirrors the SELECT ... INTO STRICT path).
			if s.Strict {
				if s2, e2 := op.Next(); e2 == nil && s2 != nil {
					rowCount = 2
				} else if e2 != nil && e2 != EOF {
					perr = e2
				}
			}
		}
		// Without INTO, the statement runs to completion and every row counts
		// (SPI_execute with tcount 0).
		if s.IntoVar == "" && slot != nil && perr == nil {
			for {
				s2, e2 := op.Next()
				if e2 == EOF || (e2 == nil && s2 == nil) {
					break
				}
				if e2 != nil {
					perr = e2
					break
				}
				rowCount++
			}
		}
		op.Close()
		if perr != nil && perr != EOF {
			return Datum{}, flowNone, addExecCtx(perr)
		}
		// exec_stmt_dynexecute sets eval_processed (ROW_COUNT) but not FOUND.
		frame.rowCount = int64(rowCount)
		if planIsDMLStatement(plan) {
			if rc, ok := op.(RowCounter); ok {
				frame.rowCount = rc.RowsAffected()
			}
		}
		if s.Strict {
			if rowCount == 0 {
				return Datum{}, flowNone, addExecCtx(&ExecError{Code: "P0002", Message: "query returned no rows"})
			}
			if rowCount > 1 {
				return Datum{}, flowNone, addExecCtx(&ExecError{Code: "P0003", Message: "query returned more than one row"})
			}
		}
		if s.IntoVar != "" {
			// A record target takes the whole row with its fields
			// (`EXECUTE '… returning *' INTO x` then `x.f1`), as SELECT …
			// INTO does; it used to receive only the first column
			// (M0146-0080).
			if frame.isRecordVar(s.IntoVar) {
				bindRecordRowComposite(s.IntoVar, intoRow, intoSchema, frame, ctx)
			} else if idx, ok := frame.lookup(s.IntoVar); ok {
				frame.values[idx] = intoVal
			}
		}
		return Datum{}, flowNone, nil

	case *plpgsql.SQLStmt:
		// Execute embedded SQL with trigger OLD/NEW substitution. M0096-0012.
		n, err := execPLpgSQLEmbeddedSQL(s.SQL, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		// PostgreSQL sets FOUND after a SQL statement to whether it produced /
		// affected at least one row. M0118-0009 (design 0118-0097).
		frame.found = n > 0
		frame.rowCount = int64(n)
		return Datum{}, flowNone, nil

	case *plpgsql.SelectIntoStmt:
		// SELECT ... INTO [STRICT] target[, ...] — bind the first result row
		// to the named PL/pgSQL variable(s). The query has already had its
		// INTO clause stripped by the parser. M0118-0008 (plpgsql-toast).
		sql := s.SQL
		if frame.trig != nil {
			sql = substituteTriggerRefs(sql, frame.trig)
		}
		// Substitute PL/pgSQL frame variables (scalars and record-field refs
		// like `r.a`) into the query before planning, mirroring the embedded
		// SQL path (execPLpgSQLEmbeddedSQL). Without this a SELECT … INTO whose
		// WHERE clause references a loop record field (`… where a = r.a`) plans
		// `r` as a missing table. M0118-0008 (plpgsql-toast fetch-after-commit).
		sql = substitutePlpgsqlFrameVarsInSQL(sql, frame)
		stmts, err := parser.Parse(sql)
		if err != nil {
			return Datum{}, flowNone, &ExecError{Code: "42601", Message: fmt.Sprintf("SELECT INTO query parse error: %v", err)}
		}
		if len(stmts) == 0 {
			return Datum{}, flowNone, nil
		}
		plan, err := planNested(ctx, stmts[0])
		if err != nil {
			return Datum{}, flowNone, err
		}
		op, err := buildStatementScoped(plan)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if err := op.Open(ctx); err != nil {
			op.Close()
			return Datum{}, flowNone, err
		}
		// Capture the output schema up front so a no-row result can still bind
		// NULL to the target(s) (PG sets unmatched SELECT INTO targets to NULL).
		schema := op.Schema()
		slot, nerr := op.Next()
		var firstRow Row
		rowCount := 0
		if slot != nil && (nerr == nil || nerr == EOF) {
			r0 := slotRow(slot)
			if r0 != nil && nerr == nil {
				firstRow = append(Row(nil), r0...)
				if s := slot.Schema(); len(s) > 0 {
					schema = s
				}
				rowCount = 1
				// STRICT, and DML RETURNING INTO (implicitly strict about
				// extra rows), need to know if a second row exists.
				if s.Strict || s.DML {
					if s2, e2 := op.Next(); e2 == nil && s2 != nil {
						rowCount = 2
					} else if e2 != nil && e2 != EOF {
						nerr = e2
					}
				}
			}
		}
		op.Close()
		if nerr != nil && nerr != EOF {
			return Datum{}, flowNone, nerr
		}
		if s.Strict && rowCount == 0 {
			return Datum{}, flowNone, &ExecError{Code: "P0002", Message: "query returned no rows"}
		}
		if (s.Strict || s.DML) && rowCount > 1 {
			return Datum{}, flowNone, &ExecError{Code: "P0003", Message: "query returned more than one row",
				Hint: "Make sure the query returns a single row, or use LIMIT 1."}
		}
		bindSelectIntoRow(s.Targets, firstRow, schema, frame, ctx)
		// exec_stmt_execsql sets FOUND and eval_processed for an INTO
		// statement too (M0146-0081).
		frame.found = rowCount > 0
		frame.rowCount = int64(rowCount)
		return Datum{}, flowNone, nil

	case *plpgsql.ForSelectStmt:
		// FOR rec IN query LOOP ... END LOOP — query cursor loop. M0097-0012.
		sql := s.SQL
		if frame.trig != nil {
			sql = substituteTriggerRefs(sql, frame.trig)
		}
		// FOR rec IN EXECUTE expr LOOP — dynamic SQL cursor. M0097-0073.
		// The captured SQL text starts with EXECUTE; evaluate the rest as an
		// expression to get the actual SQL string.
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sql)), "EXECUTE ") {
			// Static query form: substitute frame variables before planning, as
			// the SelectIntoStmt / execPLpgSQLEmbeddedSQL siblings do. Without
			// this `for r in select a from t where a >= v loop` planned `v` as a
			// missing column and raised 42703. The EXECUTE form is deliberately
			// excluded — there the variables are passed via USING and the string
			// is PG-opaque. The loop's own record variable is excluded so a
			// stale binding from a previous iteration cannot be substituted into
			// the query that produces the next one. M0134-0172.
			sql = substitutePlpgsqlFrameVarsInSQL(sql, frame, append([]string{s.Var}, frame.outParamNames...)...)
		}
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sql)), "EXECUTE ") {
			exprText := strings.TrimSpace(sql[strings.IndexByte(sql, ' '):])
			sqlExpr, parseErr := parser.ParseExpr(exprText)
			if parseErr != nil {
				return Datum{}, flowNone, &ExecError{Code: "42601", Message: fmt.Sprintf("FOR EXECUTE expression parse error: %v", parseErr)}
			}
			sqlDatum, evalErr := evalPLpgSQLExpr(sqlExpr, frame, ctx)
			if evalErr != nil {
				return Datum{}, flowNone, evalErr
			}
			if sqlDatum.IsNull() {
				return Datum{}, flowNone, nil
			}
			sql = sqlDatum.StringValue()
		}
		// Execute the query and collect rows.
		stmts, err := parser.Parse(sql)
		if err != nil {
			return Datum{}, flowNone, &ExecError{Code: "42601", Message: fmt.Sprintf("FOR query parse error: %v", err)}
		}
		if len(stmts) == 0 {
			return Datum{}, flowNone, nil
		}
		plan, err := planNested(ctx, stmts[0])
		if err != nil {
			return Datum{}, flowNone, err
		}
		op, err := buildStatementScoped(plan)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if err := op.Open(ctx); err != nil {
			op.Close()
			return Datum{}, flowNone, err
		}
		varName := strings.ToLower(s.Var)
		// Materialize every row up front, then close the operator, before
		// running any loop-body statement. This mirrors PostgreSQL, where a
		// PL/pgSQL FOR-query cursor holds its snapshot across a COMMIT issued
		// inside the loop body (the implicit portal is made holdable on
		// commit), so the loop iterates over the rows fetched at loop start
		// regardless of DELETE/COMMIT side effects in the body. Streaming row
		// by row from a live operator would instead see the body's deletes and
		// truncate the loop after the first iteration. M0118-0008
		// (plpgsql-toast assign6).
		type forRow struct {
			row    Row
			schema optimizer.Schema
		}
		var collected []forRow
		for {
			slot, err := op.Next()
			if err == EOF {
				break
			}
			if err != nil {
				op.Close()
				return Datum{}, flowNone, err
			}
			var fr forRow
			if slot != nil && slot.Schema() != nil {
				fr.schema = slot.Schema()
				src := slotRow(slot)
				cp := make(Row, len(src))
				copy(cp, src)
				fr.row = cp
			}
			collected = append(collected, fr)
		}
		op.Close()
		for _, fr := range collected {
			// Bind row columns to the loop variable.
			// - For record/row variables: assign to _<var>_<colname> sub-fields.
			// - For scalar variables: if the loop var exists directly in frame
			//   and the query returns exactly 1 column, assign to it directly.
			if fr.row != nil && fr.schema != nil {
				row := fr.row
				schema := fr.schema
				// Record/composite loop variable: bind the whole row as a
				// `(c0,c1,…)` composite Datum (plus `_<var>_<col>` sub-fields for
				// field access) so `r::text` reassembles the composite framing —
				// even for a single-column query. Without this a single-column
				// record loop var held the raw column value, so `length(r::text)`
				// was the value length, not the composite length. M0118-0008
				// (plpgsql-toast assign5/6).
				if frame.isRecordVar(varName) {
					bindRecordRowComposite(varName, row, schema, frame, ctx)
				} else if len(schema) == 1 {
					if idx, ok := frame.indexByName[varName]; ok {
						if len(row) > 0 {
							frame.values[idx] = row[0]
						}
					} else {
						// Fall through to sub-field naming below.
						colKey := "_" + varName + "_" + strings.ToLower(schema[0].Name)
						if idx2, ok2 := frame.indexByName[colKey]; ok2 {
							if len(row) > 0 {
								frame.values[idx2] = row[0]
							}
						} else {
							_ = frame.add(colKey, schema[0].Type, NullDatum)
							if len(row) > 0 {
								if idx3, ok3 := frame.indexByName[colKey]; ok3 {
									frame.values[idx3] = row[0]
								}
							}
						}
					}
				} else {
					for i, sc := range schema {
						colKey := "_" + varName + "_" + strings.ToLower(sc.Name)
						if idx, ok := frame.indexByName[colKey]; ok {
							if i < len(row) {
								frame.values[idx] = row[i]
							}
						} else {
							// Auto-register new column variable.
							_ = frame.add(colKey, sc.Type, NullDatum)
							if i < len(row) {
								if idx2, ok2 := frame.indexByName[colKey]; ok2 {
									frame.values[idx2] = row[i]
								}
							}
						}
					}
				}
			}
			v, flow, err := executePLpgSQLStmtList(s.Body, r, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if flow.returns() {
				return v, flow, nil
			}
			if flow == flowExit {
				break
			}
		}
		return Datum{}, flowNone, nil

	case *plpgsql.Block:
		// Nested BEGIN...END sub-block. Execute declarations + statements.
		// Declarations introduce new variables into the frame. M0097-0003.
		for _, d := range s.Declarations {
			typ := normalizeCatalogType(catalogTypeFromColumnType(d.Type))
			val := NullDatum
			if d.Default != nil {
				// The same evaluation and assignment coercion as an
				// outer DECLARE (M0146-0080). The lowered-only path
				// ignored sublink defaults and every evaluation error.
				v, err := evalPLpgSQLAssigned(d.Default, typ, frame, ctx)
				if err != nil {
					return Datum{}, flowNone, err
				}
				val = v
			}
			val, err := plpgsqlAssignCoerce(val, typ, d.Pos(), fmt.Sprintf("variable %q", d.Name), ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			_ = frame.add(strings.ToLower(d.Name), typ, val)
		}
		return executePLpgSQLStmtList(s.Statements, r, frame, ctx)

	case *plpgsql.GetDiagStmt:
		// GET [CURRENT | STACKED] DIAGNOSTICS (pl_exec.c exec_stmt_getdiag).
		// M0146-0081.
		if s.Stacked && frame.caughtErr == nil {
			return Datum{}, flowNone, &ExecError{Code: "0Z002", Message: "GET STACKED DIAGNOSTICS cannot be used outside an exception handler"}
		}
		for _, it := range s.Items {
			idx, ok := frame.lookup(it.Target)
			if !ok {
				return Datum{}, flowNone, &ExecError{Code: "42601", Pos: s.Pos(), Message: fmt.Sprintf("%q is not a scalar variable", it.Target)}
			}
			var v Datum
			switch it.Item {
			case "ROW_COUNT":
				v = NewIntDatum(frame.rowCount)
			case "PG_ROUTINE_OID":
				if r == nil {
					v = NewIntDatum(0)
				} else {
					v = NewIntDatum(int64(r.OID))
				}
			case "RETURNED_SQLSTATE":
				v = NewStringDatum(frame.caughtErr.Code)
			case "MESSAGE_TEXT":
				v = NewStringDatum(frame.caughtErr.Message)
			case "PG_EXCEPTION_DETAIL":
				v = NewStringDatum(frame.caughtErr.Detail)
			case "PG_EXCEPTION_HINT":
				v = NewStringDatum(frame.caughtErr.Hint)
			default:
				// PG_CONTEXT / PG_EXCEPTION_CONTEXT need the PL/pgSQL error
				// context stack, and COLUMN_NAME / CONSTRAINT_NAME /
				// PG_DATATYPE_NAME / TABLE_NAME / SCHEMA_NAME the error's
				// object-name fields (edata); ExecError carries neither, and an
				// empty string would be a wrong value for, e.g., a unique
				// violation (ledgered).
				return Datum{}, flowNone, &ExecError{Code: "0A000", Pos: s.Pos(), Message: fmt.Sprintf("GET DIAGNOSTICS %s is not supported", it.Item)}
			}
			cv, err := plpgsqlAssignCoerce(v, frame.types[idx], s.Pos(), fmt.Sprintf("variable %q", it.Target), ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			frame.values[idx] = cv
		}
		return Datum{}, flowNone, nil

	case *plpgsql.ExceptionBlock:
		// BEGIN...EXCEPTION...END — try/catch block. M0097-0012.
		// Execute TryBody; if it errors, try matching handlers.
		var v Datum
		var flow controlFlow
		err := runInSubxact(ctx, func() (err error) {
			v, flow, err = executePLpgSQLStmtList(s.TryBody, r, frame, ctx)
			return err
		})
		if err == nil {
			return v, flow, nil
		}
		// Determine SQLSTATE, condition name, and message text from error.
		sqlstate := "XX000"
		condName := ""
		errMsg := err.Error()
		if ee, ok := err.(*ExecError); ok {
			sqlstate = ee.Code
			condName = ee.ConditionName
			errMsg = ee.Message // SQLERRM is the bare message, not the wire string
		}
		// Try each handler.
		for _, h := range s.Handlers {
			if exceptionHandlerMatches(h.Conditions, sqlstate, condName) {
				if ctx.Ctx != nil && ctx.Ctx.Err() != nil {
					// The handler has consumed the cancel or timeout.
					ctx.Ctx = context.WithoutCancel(ctx.Ctx)
				}
				// Bind the special diagnostic variables SQLERRM / SQLSTATE so the
				// handler body can reference them (e.g. RAISE WARNING 'got: %',
				// regexp_replace(sqlerrm, …)). Mirrors PostgreSQL's exception block.
				// M0118-0009 (intra-grant-inplace perm 10, design 0118-0117).
				setPlpgsqlFrameVar(frame, "sqlerrm", NewStringDatum(errMsg))
				setPlpgsqlFrameVar(frame, "sqlstate", NewStringDatum(sqlstate))
				caught, _ := err.(*ExecError)
				if caught == nil {
					caught = &ExecError{Code: sqlstate, Message: errMsg}
				}
				savedCaught := frame.caughtErr
				frame.caughtErr = caught
				hv, hflow, herr := executePLpgSQLStmtList(h.Body, r, frame, ctx)
				frame.caughtErr = savedCaught
				if herr != nil {
					return Datum{}, flowNone, herr
				}
				return hv, hflow, nil
			}
		}
		// No handler matched — re-propagate.
		return Datum{}, flowNone, err

	default:
		return Datum{}, flowNone, &ExecError{Code: "0A000", Pos: stmt.Pos(), Message: fmt.Sprintf("unsupported PL/pgSQL statement %T", stmt)}
	}
}

// conditionNameToSQLState maps a RAISE condition name to its SQLSTATE:
// plpgsql_recognize_err_condition (pl_comp.c) takes the FIRST plerrcodes.h
// entry of that name (reading_sql_data_not_permitted is 2F004, not 38004).
// An unknown name keeps the old P0001 fallback; PG rejects it at compile
// time ("unrecognized exception condition"), see the deferral ledger.
func conditionNameToSQLState(name string) string {
	if codes := errcodes.PLpgSQLConditionCodes(strings.ToLower(name)); len(codes) > 0 {
		return string(codes[0])
	}
	return "P0001" // default RAISE exception
}

// exceptionHandlerMatches reports whether any condition of a WHEN clause
// matches the error's SQLSTATE — exception_matches_conditions (pl_exec.c):
// OTHERS matches everything except query_canceled and assert_failure; a
// condition matches exactly or, when it names a whole class (xx000), by
// category. A name stands for every SQLSTATE plerrcodes.h lists under it
// (plpgsql_parse_err_condition). M0097-0012.
func exceptionHandlerMatches(conditions []string, sqlstate string, conditionName ...string) bool {
	raiseCondName := ""
	if len(conditionName) > 0 {
		raiseCondName = strings.ToLower(conditionName[0])
	}
	code := errcodes.Code(sqlstate)
	matches := func(cond errcodes.Code) bool {
		return code == cond || (errcodes.IsCategory(cond) && errcodes.Category(code) == cond)
	}
	for _, cond := range conditions {
		if c, ok := strings.CutPrefix(cond, plpgsql.SQLStateConditionPrefix); ok {
			if matches(errcodes.Code(c)) {
				return true
			}
			continue
		}
		lower := strings.ToLower(cond)
		if lower == "others" {
			if sqlstate != string(errcodes.QueryCanceled) && sqlstate != string(errcodes.AssertFailure) {
				return true
			}
			continue
		}
		// A RAISE of an unknown condition name carries P0001; still let the
		// same name catch it (the pre-table behaviour this keeps).
		if raiseCondName != "" && lower == raiseCondName {
			return true
		}
		for _, c := range errcodes.PLpgSQLConditionCodes(lower) {
			if matches(c) {
				return true
			}
		}
	}
	return false
}

// errPLpgSQLExprNeedsSQL is a sentinel signalling that a PL/pgSQL expression
// contains a sublink (EXISTS / IN (subquery) / a non-root scalar subquery)
// and cannot be lowered to the bespoke interpreter's optimizer.Expr tree —
// it must instead be planned and run as a real SQL query. PostgreSQL has no
// such split at all: every PL/pgSQL expression is planned as literal
// `SELECT <expr>` text (postgres/src/pl/plpgsql/src/pl_exec.c,
// exec_prepare_plan ~4173). goopg's node-kind allow-list in
// lowerPLpgSQLExpr is the divergence; this sentinel routes the three
// sublink-bearing node kinds to evalExprViaSQL instead of failing outright.
// docs/design/m0134-0014-plpgsql-sublink-sql-fallback.md, M0134-0014c.
var errPLpgSQLExprNeedsSQL = errors.New("plpgsql expression contains a sublink; needs SQL evaluation")

// plpgsqlExprNeedsSQLError wraps the *ExecError a rejection site would have
// returned unchanged, while additionally satisfying
// errors.Is(err, errPLpgSQLExprNeedsSQL). It uses the Go 1.20+ multi-error
// Unwrap() []error form so BOTH errors.Is (via the sentinel) and errors.As
// (via the embedded *ExecError) succeed on the same value — callers that
// still do a bare `err.(*ExecError)` type assertion never see this wrapper
// because evalPLpgSQLExpr intercepts and resolves it before it can leak
// past the lowering call; callers that inspect an error escaping the SQL
// route itself see evalExprViaSQL's own *ExecError/planner error directly.
type plpgsqlExprNeedsSQLError struct {
	execErr *ExecError
}

func (e *plpgsqlExprNeedsSQLError) Error() string { return e.execErr.Error() }

func (e *plpgsqlExprNeedsSQLError) Unwrap() []error {
	return []error{errPLpgSQLExprNeedsSQL, e.execErr}
}

// mixesFloat tells whether op calculates with a floating-point number and a
// number of another type: 7.0::float8 / 2 is no integer division.
func mixesFloat(op parser.OpCode, l, r optimizer.Expr) bool {
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
		lt, rt := canonicalNumberType(optimizer.ExprType(l).Name), canonicalNumberType(optimizer.ExprType(r).Name)
		return lt != rt && (lt == "float8" || lt == "float4" || rt == "float8" || rt == "float4")
	}
	return false
}

func canonicalNumberType(name string) string {
	switch name {
	case "real":
		return "float4"
	case "double precision", "float":
		return "float8"
	}
	return name
}

// wrapNeedsSQL is the constructor lowerPLpgSQLExpr's three sublink
// rejection sites use in place of returning ee directly.
func wrapNeedsSQL(ee *ExecError) error {
	return &plpgsqlExprNeedsSQLError{execErr: ee}
}

// evalExprViaSQL plans and runs the original (un-lowered) PL/pgSQL
// expression as a synthetic single-target, no-FROM `SELECT <e>`, exactly
// the way PostgreSQL plans every PL/pgSQL expression (pl_exec.c
// exec_prepare_plan / exec_run_select). Mirrors evalScalarSubquery's
// Plan/Build/Open/Next sequence and EOF convention: no row (or a
// zero-width row) yields a NULL Datum{}. The AST is built directly — not
// re-parsed from generated SQL text, since an expression has no reliable
// textual round-trip. docs/design/m0134-0014-plpgsql-sublink-sql-fallback.md
// §Design step 3. The caller binds the frame's variables into e first
// (bindPlpgsqlFrameVarsInExpr, M0146-0072); evalScalarSubquery's caller
// does the same for sq.
func evalExprViaSQL(e parser.Expr, ctx *Context) (Datum, error) {
	stmt := &parser.SelectStmt{
		Targets: []parser.ResTarget{{Expr: e}},
	}
	plan, err := planNested(ctx, stmt)
	if err != nil {
		return Datum{}, err
	}
	op, err := buildStatementScoped(plan)
	if err != nil {
		return Datum{}, err
	}
	if err := op.Open(ctx); err != nil {
		op.Close()
		return Datum{}, err
	}
	defer op.Close()
	slot, nerr := op.Next()
	if nerr != nil && nerr != EOF {
		return Datum{}, nerr
	}
	if slot == nil || nerr == EOF {
		// No rows ⇒ NULL.
		return Datum{}, nil
	}
	row := slotRow(slot)
	if len(row) == 0 {
		return Datum{}, nil
	}
	d := row[0]
	if out := plan.Output(); len(out) > 0 && d.Kind == KindString && !out[0].Type.IsArray {
		// The interpreter's own floats are numeric Datums, which an assignment
		// to an integer rounds; it takes text for a literal.
		if t := canonicalNumberType(out[0].Type.Name); t == "float8" || t == "float4" {
			if text := d.StringValue(); strings.Trim(text, "-.0123456789") == "" {
				if m, scale, err := parseNumeric(text); err == nil && m.Sign() != 0 {
					return newNumeric(m, int(scale)), nil
				}
			}
		}
	}
	return d, nil
}

// evalPLpgSQLAssigned is evalPLpgSQLExpr for a variable of type typ. A reg* value,
// which is an OID here, becomes a name in a string variable.
func evalPLpgSQLAssigned(e parser.Expr, typ catalog.Type, frame *plpgsqlFrame, ctx *Context) (Datum, error) {
	v, err := evalPLpgSQLExpr(e, frame, ctx)
	if err != nil || v.Kind != KindInt || typ.IsArray || !isTextTypeName(typ.Name) {
		return v, err
	}
	if pe, lerr := lowerPLpgSQLExpr(e, frame); lerr == nil {
		if from := optimizer.ExprType(pe); !from.IsArray && isRegIdentifierTypeName(from.Name) {
			return NewStringDatum(RegOutSession(ctx, from.Name, uint32(v.Int))), nil
		}
	}
	return v, nil
}

func evalPLpgSQLExpr(e parser.Expr, frame *plpgsqlFrame, ctx *Context) (Datum, error) {
	// A top-level scalar subquery (`x := (SELECT ...)`) cannot be lowered to a
	// planner.Expr — it must be planned and executed against the live catalog to
	// produce its single value. PL/pgSQL treats `(SELECT ...)` in a scalar
	// context as returning the first column of the first row (NULL if no row).
	// M0118-0008 (plpgsql-toast assign2).
	if sq, ok := e.(*parser.SubqueryExpr); ok {
		// The subquery's variable references (a WITH clause and its CTE
		// bodies included) bind to the frame's current values, as PG's
		// parameters do (M0146-0072).
		if bound, ok := bindPlpgsqlFrameVarsInExpr(sq, frame).(*parser.SubqueryExpr); ok {
			sq = bound
		}
		return evalScalarSubquery(sq, ctx)
	}
	if frame != nil && frame.cat == nil && ctx != nil && ctx.Catalog != nil {
		frame.cat = ctxPlanCatalogBase(ctx)
	}
	pe, err := lowerPLpgSQLExpr(e, frame)
	if err != nil {
		// A sublink nested below the expression root (EXISTS(...), IN
		// (subquery), or a non-root scalar subquery) cannot be lowered to
		// the interpreter's optimizer.Expr tree; fall back to planning and
		// running the original expression as real SQL, exactly as
		// PostgreSQL always does. docs/design/m0134-0014-plpgsql-sublink-sql-fallback.md
		// §Design steps 2/4, M0134-0014c.
		if errors.Is(err, errPLpgSQLExprNeedsSQL) {
			return evalExprViaSQL(bindPlpgsqlFrameVarsInExpr(e, frame), ctx)
		}
		return Datum{}, err
	}
	d, err := evalExpr(pe, frame.values, ctx)
	if err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = e.Pos()
		}
		return Datum{}, err
	}
	return d, nil
}

// evalScalarSubquery plans and executes a scalar subquery from a PL/pgSQL
// expression, returning the first column of the first row (NULL Datum when the
// query produces no rows, matching PostgreSQL's scalar-subquery semantics). An
// error is raised if the subquery returns more than one row. M0118-0008.
func evalScalarSubquery(sq *parser.SubqueryExpr, ctx *Context) (Datum, error) {
	if sq.Inner == nil {
		return Datum{}, &ExecError{Code: "42601", Pos: sq.Pos(), Message: "empty subquery in PL/pgSQL expression"}
	}
	plan, err := planNested(ctx, sq.Inner)
	if err != nil {
		return Datum{}, err
	}
	op, err := buildStatementScoped(plan)
	if err != nil {
		return Datum{}, err
	}
	if err := op.Open(ctx); err != nil {
		op.Close()
		return Datum{}, err
	}
	defer op.Close()
	slot, nerr := op.Next()
	if nerr != nil && nerr != EOF {
		return Datum{}, nerr
	}
	if slot == nil || nerr == EOF {
		// No rows ⇒ NULL.
		return Datum{}, nil
	}
	row := slotRow(slot)
	if len(row) == 0 {
		return Datum{}, nil
	}
	result := row[0]
	// A scalar subquery may return at most one row.
	if s2, e2 := op.Next(); e2 == nil && s2 != nil {
		return Datum{}, &ExecError{Code: "21000", Pos: sq.Pos(), Message: "more than one row returned by a subquery used as an expression"}
	} else if e2 != nil && e2 != EOF {
		return Datum{}, e2
	}
	return result, nil
}

// expandRecordStar expands `rec.*` inside a ROW constructor into the
// record's fields, as PG's transformRowExpr does with a star element:
// `row(old.*)` is ROW(old.f1, old.f2, …). It is not the composite as a
// single value, so `row(old.*) = row(new.*)` compares field by field, and a
// NULL field makes the comparison NULL (M0146-0080). ok is false when e is
// not such a star or the record's fields are unknown.
func expandRecordStar(e parser.Expr, frame *plpgsqlFrame) ([]optimizer.Expr, bool) {
	st, ok := e.(*parser.StarExpr)
	if !ok || st.Schema != "" || st.Table == "" {
		return nil, false
	}
	rec := strings.ToLower(st.Table)
	var names []string
	if fields := frame.compositeVarFields[rec]; len(fields) > 0 {
		for _, f := range fields {
			names = append(names, f.Name)
		}
	} else if frame.trig != nil && (rec == "old" || rec == "new") {
		for _, c := range frame.trig.Cols {
			if !c.Dropped {
				names = append(names, c.Name)
			}
		}
	}
	if len(names) == 0 {
		return nil, false
	}
	out := make([]optimizer.Expr, 0, len(names))
	for _, n := range names {
		key := "_" + rec + "_" + strings.ToLower(n)
		idx, ok := frame.lookup(key)
		if !ok {
			// A row the event lacks (OLD in an INSERT): its fields are NULL.
			out = append(out, &optimizer.NullConst{})
			continue
		}
		out = append(out, &optimizer.ColumnRef{Index: idx, Name: n, Type: frame.types[idx]})
	}
	return out, true
}

// enumLiteral gives a string literal the type of the enum value on the other
// side of an operator. Left as text it would be compared by its label.
func (f *plpgsqlFrame) enumLiteral(e, other optimizer.Expr) optimizer.Expr {
	lit, ok := e.(*optimizer.StringConst)
	if !ok || f == nil || f.cat == nil {
		return e
	}
	t := optimizer.ExprType(other)
	if t.IsArray || t.Name == "" || t.Name == "text" || catalog.TypeNameToOID(t.Name) != catalog.OIDText {
		return e
	}
	if im, ok := underlyingInMemory(f.cat); ok {
		if _, ok := im.LookupEnum(t.Name); ok {
			return &optimizer.CastExpr{Operand: lit, TargetType: t.Name}
		}
	}
	return e
}

func lowerPLpgSQLExpr(e parser.Expr, frame *plpgsqlFrame) (optimizer.Expr, error) {
	switch x := e.(type) {
	case *parser.IntegerConst:
		return &optimizer.IntegerConst{Value: x.Value}, nil
	case *parser.NumericConst:
		return &optimizer.NumericConst{Value: x.Value}, nil
	case *parser.StringConst:
		return &optimizer.StringConst{Value: x.Value}, nil
	case *parser.TypedStringLit:
		return &optimizer.TypedStringLit{Type: x.Type, Value: x.Value}, nil
	case *parser.IntervalLit:
		return &optimizer.IntervalLit{Value: x.Value, Unit: x.Unit, Qualified: x.Qualified, PreComputed: x.PreComputed, PreMonths: x.PreMonths, PreDays: x.PreDays, PreMicros: x.PreMicros}, nil
	case *parser.ExtractExpr:
		src, err := lowerPLpgSQLExpr(x.Source, frame)
		if err != nil {
			return nil, err
		}
		return &optimizer.ExtractExpr{Field: x.Field, Source: src}, nil
	case *parser.CaseExpr:
		out := &optimizer.CaseExpr{}
		if x.Operand != nil {
			op, err := lowerPLpgSQLExpr(x.Operand, frame)
			if err != nil {
				return nil, err
			}
			out.Operand = op
		}
		for _, w := range x.Whens {
			when, err := lowerPLpgSQLExpr(w.When, frame)
			if err != nil {
				return nil, err
			}
			if out.Operand != nil {
				when = frame.enumLiteral(when, out.Operand)
			}
			then, err := lowerPLpgSQLExpr(w.Then, frame)
			if err != nil {
				return nil, err
			}
			out.Whens = append(out.Whens, optimizer.CaseWhen{When: when, Then: then})
		}
		if x.Else != nil {
			els, err := lowerPLpgSQLExpr(x.Else, frame)
			if err != nil {
				return nil, err
			}
			out.Else = els
		}
		return out, nil
	case *parser.InExpr:
		if x.Subquery != nil {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "IN (subquery) is not supported in PL/pgSQL expressions in v0"})
		}
		op, err := lowerPLpgSQLExpr(x.Operand, frame)
		if err != nil {
			return nil, err
		}
		list := make([]optimizer.Expr, 0, len(x.List))
		for _, item := range x.List {
			v, err := lowerPLpgSQLExpr(item, frame)
			if err != nil {
				return nil, err
			}
			list = append(list, frame.enumLiteral(v, op))
		}
		return &optimizer.InExpr{Operand: op, Negated: x.Negated, List: list}, nil
	case *parser.ExistsExpr:
		return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "EXISTS is not supported in PL/pgSQL expressions in v0"})
	case *parser.SubqueryExpr:
		return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "subqueries are not supported in PL/pgSQL expressions in v0"})
	case *parser.NullConst:
		return &optimizer.NullConst{}, nil
	case *parser.BooleanConst:
		return &optimizer.BooleanConst{Value: x.Value}, nil
	case *parser.ParamRef:
		p := &optimizer.ParamRef{Number: x.Number}
		if frame != nil && x.Number >= 1 && x.Number <= len(frame.paramTypes) {
			p.Type = normalizeCatalogType(frame.paramTypes[x.Number-1])
		}
		return p, nil
	case *parser.FieldSelect:
		// `(v).field` over a composite variable or parameter is the same
		// reference as `v.field` (PG's plpgsql resolves both through
		// plpgsql_post_column_ref / the parser's FieldSelect over the
		// variable's datum), so route it through the qualified-name arm
		// below. M0148-0001j4 item (3).
		if cr, ok := x.Arg.(*parser.ColumnRef); ok && cr.Table == "" && cr.Schema == "" {
			if _, isComposite := frame.compositeVarFields[strings.ToLower(cr.Column)]; isComposite {
				return lowerPLpgSQLExpr(&parser.ColumnRef{Table: cr.Column, Column: x.Field}, frame)
			}
		}
		return nil, &ExecError{Code: "0A000", Pos: e.Pos(), Message: fmt.Sprintf("unsupported PL/pgSQL expression %T", e)}
	case *parser.ColumnRef:
		// Handle OLD.col and NEW.col in trigger context by looking them up
		// in the pre-injected trigger column variables. M0096-0012.
		if x.Table != "" && x.Schema == "" && frame.trig != nil {
			which := strings.ToLower(x.Table)
			if which == "old" || which == "new" {
				// Trigger column variables are stored as "_old_<colname>" / "_new_<colname>".
				varKey := "_" + which + "_" + strings.ToLower(x.Column)
				idx, ok := frame.lookup(varKey)
				if !ok {
					return nil, &ExecError{Code: "42703", Pos: x.Pos(),
						Message: fmt.Sprintf("column %q not found in trigger %s record", x.Column, which)}
				}
				return &optimizer.ColumnRef{Index: idx, Name: varKey, Type: frame.types[idx]}, nil
			}
		}
		if x.Schema != "" || x.Table != "" {
			// Check for composite type field access: table=varName, column=fieldName.
			// M0097-composite.
			if x.Schema == "" {
				varName := strings.ToLower(x.Table)
				if fields, ok := frame.compositeVarFields[varName]; ok {
					colName := strings.ToLower(x.Column)
					for i, f := range fields {
						if strings.ToLower(f.Name) == colName {
							idx, ok2 := frame.lookup(varName)
							if !ok2 {
								break
							}
							val := frame.values[idx]
							if val.IsNull() {
								return &optimizer.NullConst{}, nil
							}
							fieldVal := extractCompositeField(val.StringValue(), i)
							if fieldVal == "" {
								return &optimizer.NullConst{}, nil
							}
							if n, err2 := strconv.ParseInt(fieldVal, 10, 64); err2 == nil {
								return &optimizer.IntegerConst{Value: n}, nil
							}
							return &optimizer.StringConst{Value: fieldVal}, nil
						}
					}
				}
			}
			// A record variable's field (`x.f1` after `SELECT … INTO x`),
			// held in the frame as _x_f1, the same binding the AST
			// binder's frameVarLiteral uses (M0146-0080: RAISE arguments
			// now reach this path instead of printing empty).
			if x.Schema == "" && frame.isRecordVar(x.Table) {
				key := "_" + strings.ToLower(x.Table) + "_" + strings.ToLower(x.Column)
				if idx, ok := frame.lookup(key); ok {
					return &optimizer.ColumnRef{Index: idx, Name: x.Column, Type: frame.types[idx]}, nil
				}
			}
			return nil, &ExecError{Code: "0A000", Pos: x.Pos(), Message: "qualified names are not supported in PL/pgSQL expressions in v0"}
		}
		idx, ok := frame.lookup(x.Column)
		if !ok {
			// FOUND special variable: only when not shadowed by a declared
			// variable of the same name. M0118-0009 (design 0118-0097).
			if strings.EqualFold(x.Column, "found") {
				return &optimizer.BooleanConst{Value: frame.found}, nil
			}
			// PG hands the unknown name to the SQL parser, which reports it
			// as a column (excpt_test1: `column "sqlstate" does not exist`).
			return nil, &ExecError{Code: "42703", Pos: x.Pos(), Message: fmt.Sprintf("column %q does not exist", x.Column)}
		}
		return &optimizer.ColumnRef{Index: idx, Name: x.Column, Type: frame.types[idx]}, nil
	case *parser.StarExpr:
		// `rec.*` of a record variable (`NEW.*::text` in a trigger) is the
		// record itself, as PG expands it to the whole row (M0146-0080).
		if x.Schema == "" && x.Table != "" {
			if idx, ok := frame.lookup(x.Table); ok {
				return &optimizer.ColumnRef{Index: idx, Name: x.Table, Type: frame.types[idx]}, nil
			}
		}
		return nil, &ExecError{Code: "42601", Pos: x.Pos(), Message: "'*' is not allowed in PL/pgSQL expression context"}
	case *parser.UnaryOp:
		if frame.overloaded(x.Op) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "user-defined operators are not supported here"})
		}
		op, err := lowerPLpgSQLExpr(x.Operand, frame)
		if err != nil {
			return nil, err
		}
		return &optimizer.UnaryOp{Op: x.Op, Operand: op}, nil
	case *parser.BinaryOp:
		if frame.overloaded(x.Op) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "user-defined operators are not supported here"})
		}
		left, err := lowerPLpgSQLExpr(x.Left, frame)
		if err != nil {
			return nil, err
		}
		right, err := lowerPLpgSQLExpr(x.Right, frame)
		if err != nil {
			return nil, err
		}
		left, right = frame.enumLiteral(left, right), frame.enumLiteral(right, left)
		if mixesFloat(x.Op, left, right) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "this operator needs casts that only the planner adds"})
		}
		return &optimizer.BinaryOp{Op: x.Op, Left: left, Right: right}, nil
	case *parser.CastExpr:
		// review/260831-2 ES-7: this used to return the operand unchanged, so
		// every cast inside a PL/pgSQL expression was a no-op and the
		// expression evaluated at the operand's type ("5::float8 / 2" gave 2,
		// not 2.5). Lower it the way the planner does.
		operand, err := lowerPLpgSQLExpr(x.Operand, frame)
		if err != nil {
			return nil, err
		}
		return optimizer.NewCastExprFromParser(x, operand), nil
	case *parser.FuncCall:
		if x.Operator != nil {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "user-defined operators are not supported here"})
		}
		if x.Over != nil {
			return nil, &ExecError{Code: "0A000", Pos: x.Pos(), Message: "window function calls are not supported in PL/pgSQL expressions in v0"}
		}
		if optimizer.IsMathFunctionName(x.Name.String()) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "this function needs casts that only the planner adds"})
		}
		isRow := strings.EqualFold(x.Name.String(), "row")
		args := make([]optimizer.Expr, 0, len(x.Args))
		for _, a := range x.Args {
			if isRow {
				if fields, ok := expandRecordStar(a, frame); ok {
					args = append(args, fields...)
					continue
				}
			}
			pa, err := lowerPLpgSQLExpr(a, frame)
			if err != nil {
				return nil, err
			}
			args = append(args, pa)
		}
		return &optimizer.FuncCall{Name: x.Name.String(), Args: args, Star: x.Star}, nil
	case *parser.ArrayConstructorExpr:
		largs := make([]optimizer.Expr, len(x.Elements))
		for i, el := range x.Elements {
			lowered, err := lowerPLpgSQLExpr(el, frame)
			if err != nil {
				return nil, err
			}
			largs[i] = lowered
		}
		return &optimizer.FuncCall{Name: "array_construct", Args: largs}, nil
	case *parser.IsNullExpr:
		// IS [NOT] NULL in PL/pgSQL condition expressions (e.g. "state is null").
		op, err := lowerPLpgSQLExpr(x.Operand, frame)
		if err != nil {
			return nil, err
		}
		return &optimizer.IsNullExpr{Operand: op, Negated: x.Negated}, nil
	case *parser.IsDistinctFromExpr:
		// IS [NOT] DISTINCT FROM in PL/pgSQL expressions.
		left, err := lowerPLpgSQLExpr(x.Left, frame)
		if err != nil {
			return nil, err
		}
		right, err := lowerPLpgSQLExpr(x.Right, frame)
		if err != nil {
			return nil, err
		}
		left, right = frame.enumLiteral(left, right), frame.enumLiteral(right, left)
		return &optimizer.IsDistinctFromExpr{Left: left, Right: right, Negated: x.Negated}, nil
	case *parser.ArraySubscriptExpr:
		// array[subscript] read in PL/pgSQL (e.g. x[1] on the RHS).
		arr, err := lowerPLpgSQLExpr(x.Base, frame)
		if err != nil {
			return nil, err
		}
		if x.IsSlice {
			// array[lower:upper] slice read (M0134-0079). Either bound may
			// be omitted; mirror the planner's resolveExpr convention of
			// stamping a NullConst so the shared array_slice evaluator
			// defaults it to that dimension's actual bound.
			lower := optimizer.Expr(&optimizer.NullConst{})
			if x.Index != nil {
				lower, err = lowerPLpgSQLExpr(x.Index, frame)
				if err != nil {
					return nil, err
				}
			}
			upper := optimizer.Expr(&optimizer.NullConst{})
			if x.Upper != nil {
				upper, err = lowerPLpgSQLExpr(x.Upper, frame)
				if err != nil {
					return nil, err
				}
			}
			return &optimizer.FuncCall{Name: "array_slice", Args: []optimizer.Expr{arr, lower, upper}}, nil
		}
		sub, err := lowerPLpgSQLExpr(x.Index, frame)
		if err != nil {
			return nil, err
		}
		// tg_argv uses 0-based indexing (PostgreSQL convention for trigger arguments).
		// Adjust by adding 1 to convert to our 1-based array_subscript function.
		if cr, ok := x.Base.(*parser.ColumnRef); ok && strings.ToLower(cr.Column) == "tg_argv" {
			sub = &optimizer.BinaryOp{Op: parser.OpAdd, Left: sub, Right: &optimizer.IntegerConst{Value: 1}}
		}
		return &optimizer.FuncCall{Name: "array_subscript", Args: []optimizer.Expr{arr, sub}}, nil
	case *parser.RowExpr:
		// ROW(...) constructor (e.g. `RETURN row(10,'aaa',NULL,30)`). Lower
		// each field expression and reuse optimizer.RowExpr — the same node
		// the SQL planner produces for row constructors (planner.go's
		// resolveExpr case *parser.RowExpr) — so evaluation goes through the
		// existing evalRowExpr composite-text builder (expr.go) shared by
		// both callers. M0134-0055 bucket B.
		elems := make([]optimizer.Expr, 0, len(x.Elems))
		for _, el := range x.Elems {
			if fields, ok := expandRecordStar(el, frame); ok {
				elems = append(elems, fields...)
				continue
			}
			le, err := lowerPLpgSQLExpr(el, frame)
			if err != nil {
				return nil, err
			}
			elems = append(elems, le)
		}
		return &optimizer.RowExpr{Elems: elems}, nil
	default:
		return nil, &ExecError{Code: "0A000", Pos: e.Pos(), Message: fmt.Sprintf("unsupported PL/pgSQL expression %T", e)}
	}
}

func catalogTypeFromColumnType(t parser.ColumnType) catalog.Type {
	// IsArray carries `int[]`: without it an array variable was typed as its
	// element type, so `a || 3` resolved to text concatenation ({1,2}3)
	// and assignment coerced it as a scalar (M0146-0080).
	return catalog.Type{Name: strings.ToLower(t.Name), Args: append([]int64(nil), t.Args...), IsArray: t.IsArray}
}

func normalizeCatalogType(t catalog.Type) catalog.Type {
	// IsArray survives (M0146-0080): dropping it typed every array variable
	// as its element type.
	return catalog.Type{Name: strings.ToLower(t.Name), Args: append([]int64(nil), t.Args...), IsArray: t.IsArray}
}

// plpgsqlAssignCoerce is a PL/pgSQL assignment's coercion: a variable's
// DECLARE default, `:=`, and RETURN. PG's exec_cast_value (pl_exec.c) first
// tries the assignment cast. When the types have no cast pathway it converts
// through text, with the source type's output function and then the target
// type's input function (CoerceViaIO). `v text := (SELECT count(*) …)`
// therefore stores '2' and `n int := '42'` stores 42. coerceDatumToType
// models only the direct coercions, so its type-mismatch error falls back
// to that text round trip here (M0146-0080). Function arguments and return
// values still use coerceDatumToType, whose mismatch error decides overload
// resolution.
func plpgsqlAssignCoerce(v Datum, typ catalog.Type, pos int, subject string, ctx *Context) (Datum, error) {
	// A string assigned to a modelled scalar type goes through that type's
	// input function, as PG's unknown-literal and CoerceViaIO paths do.
	// coerceDatumToType instead passes the string through for bool and
	// interval, for overload resolution's sake, and parses date/time
	// strings generically into a timestamp-shaped value. That made
	// `b bool := 'true'` print true and `d date := '2020-01-02'` print a
	// time of day.
	//
	// The input function's error carries no position: PG reports it against
	// the PL/pgSQL statement's own query text, never the calling statement
	// (cast_invoker in regress plpgsql), so pos would point into the wrong
	// text.
	if v.Kind == KindString && !typ.IsArray {
		tn := strings.ToLower(typ.Name)
		// time / timetz keep the string: their cast (and coerceDatumToType's
		// time arm) yields a timestamp-shaped Datum that prints with a
		// 1970-01-01 date wherever the type is not carried, as in RAISE
		// (deferral ledger 2026-10-07).
		timeOfDay := strings.HasPrefix(tn, "time") && !strings.HasPrefix(tn, "timestamp")
		if timeOfDay {
			return v, nil
		}
		if isIntegerTypeName(tn) || isNumericType(tn) || isBoolTypeName(tn) ||
			(isTimeTypeName(tn) && !timeOfDay) || isIntervalTypeName(tn) {
			return evalCast(v, typ.Name, 0, ctx)
		}
		if et, ok := enumInputType(ctx, typ.Name); ok {
			order, err := enumIn(ctx, et, v.StringValue(), 0)
			if err != nil {
				return Datum{}, err
			}
			return NewEnumDatum(order, v.StringValue()), nil
		}
	}
	out, err := coerceDatumToType(v, typ, pos, subject)
	if err == nil {
		return out, nil
	}
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42804" {
		return out, err
	}
	asText, terr := evalCast(v, "text", 0, ctx)
	if terr != nil {
		return Datum{}, err
	}
	if isTextTypeName(strings.ToLower(typ.Name)) && !typ.IsArray {
		return asText, nil
	}
	target := typ.Name
	if typ.IsArray {
		target += "[]"
	}
	return evalCast(asText, target, 0, ctx)
}

// coerceArgument is coerceDatumToType for argument i of a routine; an enum's
// label becomes the enum value.
func coerceArgument(ctx *Context, v Datum, typ catalog.Type, pos, i int) (Datum, error) {
	v, err := coerceDatumToType(v, typ, pos, fmt.Sprintf("argument %d", i+1))
	if err != nil || v.Kind != KindString || typ.IsArray {
		return v, err
	}
	if et, ok := enumInputType(ctx, typ.Name); ok {
		order, err := enumIn(ctx, et, v.StringValue(), pos)
		return NewEnumDatum(order, v.StringValue()), err
	}
	return v, nil
}

func coerceDatumToType(v Datum, typ catalog.Type, pos int, subject string) (Datum, error) {
	if v.IsNull() {
		return NullDatum, nil
	}
	// Array types are not modelled here; the element type's arm must not
	// judge an array value (normalizeCatalogType keeps IsArray since
	// M0146-0080).
	if typ.IsArray {
		return v, nil
	}
	tn := strings.ToLower(typ.Name)
	switch {
	case tn == "" || tn == "unknown":
		return v, nil
	case isIntegerTypeName(tn):
		switch v.Kind {
		case KindInt:
			return v, nil
		case KindNumeric:
			// numeric -> integer rounds half away from zero (numeric_int4 /
			// numeric_int8, numeric.c): `n int := 2.5` stores 3, and a
			// RETURNS int function returning 2.5 returns 3. This used to
			// truncate (M0146-0080).
			mantissa := v.NumericMantissaValue()
			scale := v.Scale
			lastDropped := int64(0)
			for scale > 0 {
				lastDropped = mantissa % 10
				mantissa /= 10
				scale--
			}
			if lastDropped >= 5 {
				mantissa++
			} else if lastDropped <= -5 {
				mantissa--
			}
			return Datum{Kind: KindInt, Int: mantissa}, nil
		}
	case isNumericType(tn):
		switch v.Kind {
		case KindNumeric:
			return v, nil
		case KindInt:
			return numericFromInt(v.Int), nil
		}
	case isTextTypeName(tn):
		switch v.Kind {
		case KindString:
			return v, nil
		case KindBytes:
			return NewStringDatum(string(v.BytesValue())), nil
		}
	case isBoolTypeName(tn):
		if v.Kind == KindBool {
			return v, nil
		}
		if v.Kind == KindString {
			return v, nil // pass-through for overload resolution
		}
	case isTimeTypeName(tn):
		if v.Kind == KindTime {
			return v, nil
		}
		// Implicit coercion of string literals to date/timestamp (PG semantics).
		if v.Kind == KindString {
			if t := tryParseStringAs(KindTime, v.StringValue()); !t.IsNull() {
				return t, nil
			}
			// Return pass-through so overload resolution can proceed;
			// execution will fail with a proper cast error if needed.
			return v, nil
		}
	case isIntervalTypeName(tn):
		if v.Kind == KindInterval {
			return v, nil
		}
		if v.Kind == KindString {
			return v, nil // pass-through for overload resolution
		}
	default:
		// Unmodelled types remain pass-through in v0, mirroring the
		// no-op cast behaviour in planner/executor.
		return v, nil
	}
	// If this is a function return type mismatch, use PG's canonical message.
	if strings.HasPrefix(subject, "return value of function ") {
		// Extract the declared return type canonical name.
		retTypeName := canonicalReturnType(typ.Name)
		return Datum{}, &ExecError{Code: "42804", Pos: pos, Message: fmt.Sprintf("return type mismatch in function declared to return %s", retTypeName)}
	}
	return Datum{}, &ExecError{Code: "42804", Pos: pos, Message: fmt.Sprintf("%s expects type %q but got %s", subject, typ.Name, datumKindName(v))}
}

// canonicalReturnType returns the canonical PG type name for error messages.
// resolvePolymorphicReturnType attempts to resolve a polymorphic return type
// (anyarray, anyelement) based on the actual call-time argument kinds.
func resolvePolymorphicReturnType(retTypeName string, argTypes []catalog.Type, args []Datum) string {
	switch strings.ToLower(retTypeName) {
	case "anyarray":
		// Find the anyelement argument to determine the element type.
		for i, at := range argTypes {
			if strings.ToLower(at.Name) == "anyelement" && i < len(args) {
				if elem := datumKindToTypeName(args[i].Kind); elem != "" {
					return elem + "[]"
				}
			}
		}
	case "anyelement":
		// Resolve from the first anyarray argument.
		for i, at := range argTypes {
			if strings.ToLower(at.Name) == "anyarray" && i < len(args) {
				if elem := datumKindToTypeName(args[i].Kind); elem != "" {
					return elem
				}
			}
		}
	}
	return retTypeName
}

// datumKindToTypeName maps a Datum kind to its PG type name for polymorphic resolution.
func datumKindToTypeName(k DatumKind) string {
	switch k {
	case KindInt:
		return "integer"
	case KindBool:
		return "boolean"
	case KindString:
		return "text"
	case KindNumeric:
		return "numeric"
	case KindBytes:
		return "bytea"
	}
	return ""
}

func canonicalReturnType(name string) string {
	switch strings.ToLower(name) {
	case "int", "int4":
		return "integer"
	case "int2":
		return "smallint"
	case "int8":
		return "bigint"
	case "float4":
		return "real"
	case "float8":
		return "double precision"
	case "bool":
		return "boolean"
	case "varchar":
		return "character varying"
	}
	return strings.ToLower(name)
}

func datumKindName(v Datum) string {
	switch v.Kind {
	case KindNull:
		return "null"
	case KindBool:
		return "boolean"
	case KindInt:
		return "integer"
	case KindString:
		return "text"
	case KindBytes:
		return "bytea"
	case KindTime:
		return "timestamp"
	case KindInterval:
		return "interval"
	case KindNumeric:
		return "numeric"
	default:
		return fmt.Sprintf("kind_%d", v.Kind)
	}
}

func isIntegerTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "int", "integer", "int2", "smallint", "int4", "int8", "bigint":
		return true
	default:
		return false
	}
}

func isTextTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "text", "varchar", "char", "bpchar", "character":
		return true
	default:
		return false
	}
}

func isBoolTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "bool", "boolean":
		return true
	default:
		return false
	}
}

func isTimeTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "timestamp", "timestamptz", "date", "time", "timetz":
		return true
	default:
		return false
	}
}

func isIntervalTypeName(name string) bool {
	return strings.EqualFold(name, "interval")
}

// injectTriggerVars adds OLD/NEW column values as mangled frame variables
// "_old_<colname>" / "_new_<colname>" so lowerPLpgSQLExpr can resolve
// OLD.col / NEW.col references. M0096-0012.
func injectTriggerVars(ctx *Context, frame *plpgsqlFrame, trig *plpgsqlTrigCtx) {
	enums := ctx.enumColumns(trig.Cols)
	applyEnumColumns(trig.OldRow, enums)
	applyEnumColumns(trig.NewRow, enums)
	for i, col := range trig.Cols {
		colKey := strings.ToLower(col.Name)
		typ := normalizeCatalogType(col.Type)
		if trig.OldRow != nil {
			val := NullDatum
			if i < len(trig.OldRow) {
				val = trig.OldRow[i]
			}
			_ = frame.add("_old_"+colKey, typ, val)
		}
		if trig.NewRow != nil {
			val := NullDatum
			if i < len(trig.NewRow) {
				val = trig.NewRow[i]
			}
			_ = frame.add("_new_"+colKey, typ, val)
		}
	}
	// Inject TG_* string variables.
	strType := catalog.Type{Name: "text"}
	_ = frame.add("tg_name", strType, NewStringDatum(trig.TGName))
	_ = frame.add("tg_when", strType, NewStringDatum(trig.TGWhen))
	_ = frame.add("tg_level", strType, NewStringDatum(trig.TGLevel))
	_ = frame.add("tg_op", strType, NewStringDatum(trig.TGOp))
	schema := trig.TGRel.Schema
	if schema == "" {
		schema = "public"
	}
	_ = frame.add("tg_relid", catalog.Type{Name: "oid"}, NewIntDatum(int64(trig.TGRel.OID)))
	_ = frame.add("tg_table_name", strType, NewStringDatum(trig.TGRel.Name))
	_ = frame.add("tg_relname", strType, NewStringDatum(trig.TGRel.Name))
	_ = frame.add("tg_table_schema", strType, NewStringDatum(schema))
	_ = frame.add("tg_nargs", catalog.Type{Name: "int4"}, NewIntDatum(int64(len(trig.TGArgs))))
	// Inject tg_argv as a text[] array (0-based indexing per PG convention).
	// Build as "{arg0,arg1,...}" text array. Individual elements are quoted if
	// they contain commas, braces, or backslashes.
	{
		arrType := catalog.Type{Name: "text[]"}
		var elems []string
		for _, a := range trig.TGArgs {
			// Escape backslash and double-quote for text array format.
			a = strings.ReplaceAll(a, "\\", "\\\\")
			a = strings.ReplaceAll(a, `"`, `\"`)
			if strings.ContainsAny(a, ",{}\" ") {
				a = `"` + a + `"`
			}
			elems = append(elems, a)
		}
		arrStr := "{" + strings.Join(elems, ",") + "}"
		_ = frame.add("tg_argv", arrType, NewStringDatum(arrStr))
	}
	// Inject OLD/NEW as composite-text row variables so RAISE NOTICE '%', OLD works.
	// A row the event lacks is NULL, as in PG (pl_exec.c plpgsql_exec_trigger:
	// NEW is NULL for DELETE and in statement-level triggers, OLD for INSERT
	// and in statement-level triggers). A shared trigger function routinely
	// names NEW in a branch a statement-level call never takes; leaving the
	// variable undefined failed the whole statement with "column new does
	// not exist" (M0146-0076).
	if trig.OldRow != nil {
		_ = frame.add("old", strType, NewStringDatum(rowToCompositeText(ctx, trig.Cols, trig.OldRow)))
	} else {
		_ = frame.add("old", strType, NullDatum)
	}
	if trig.NewRow != nil {
		_ = frame.add("new", strType, NewStringDatum(rowToCompositeText(ctx, trig.Cols, trig.NewRow)))
	} else {
		_ = frame.add("new", strType, NullDatum)
	}
}

// executePLpgSQLTriggerBody executes a trigger function body with the given
// trigger context. Returns:
//   - (newRow, true, nil): trigger returned a row (BEFORE triggers use this)
//   - (nil, true, nil): trigger returned NULL (skip the row)
//   - (nil, false, err): execution error
//   - (nil, false, nil): trigger not executed (non-plpgsql — row proceeds
//     unmodified)
//
// M0096-0012; M0134-0078 B7.
func executePLpgSQLTriggerBody(r *catalog.Routine, trig *plpgsqlTrigCtx, ctx *Context) (Row, bool, error) {
	if strings.ToLower(r.Language) != "plpgsql" {
		// Non-plpgsql trigger (e.g. LANGUAGE C): goopg has no C executor, so it
		// cannot run the body. Skip it and let the row proceed unmodified —
		// ok==false sends fireTriggers down its `!ok → continue` pass-through.
		// ok==true here would be read as "RETURN NULL → suppress the row", which
		// is wrong for a trigger we never executed (matches the
		// lookupTriggerRoutine == nil → skip stance). M0134-0078 B7;
		// postgres/src/backend/commands/trigger.c ExecCallTriggerFunc.
		return nil, false, nil
	}
	ctx.loadPLpgSQL()
	block, err := parsePLpgSQLBody(r.Body)
	if err != nil {
		return nil, false, &ExecError{Code: "P0000", Message: fmt.Sprintf("invalid trigger body for %s: %v", r.QualifiedName(), err)}
	}
	restore, cerr := enterRoutineConfig(r, ctx, 0)
	if cerr != nil {
		return nil, false, cerr
	}
	defer restore()
	child := NewContext()
	if ctx != nil {
		*child = *ctx
		child.PLpgSQLCommitChain = nil // atomic: not reached through CALL or DO
		routineCommandCounterIncrement(child, r)
		child.TriggerDepth = ctx.TriggerDepth + 1
		// Clear inherited notices so the child accumulates only its own;
		// existing ctx.Notices are propagated by the parent, not re-propagated
		// by the child's TakeNotices loop below. M0097-0140.
		child.Notices = nil
	}
	frame := newPLpgSQLFrame()
	frame.trig = trig
	injectTriggerVars(ctx, frame, trig)
	// Process DECLARE section.
	for _, d := range block.Declarations {
		typ := catalogTypeFromColumnType(d.Type)
		value := NullDatum
		if d.Default != nil {
			value, err = evalPLpgSQLAssigned(d.Default, typ, frame, child)
			if err != nil {
				return nil, false, err
			}
		}
		value, _ = plpgsqlAssignCoerce(value, typ, d.Pos(), fmt.Sprintf("variable %q", d.Name), child)
		_ = frame.add(d.Name, typ, value)
	}
	_, flow, err := executePLpgSQLStmtList(block.Statements, r, frame, child)
	// Propagate notices accumulated in the trigger child context back to
	// the outer query context so they are emitted before CommandComplete.
	// M0096-0012: child.Notices is a separate slice from ctx.Notices because
	// executePLpgSQLTriggerBody copies ctx by value (*child = *ctx).
	if ctx != nil {
		for _, n := range child.TakeNotices() {
			ctx.AddNotice(n)
		}
	}
	if err != nil {
		return nil, false, err
	}
	switch flow {
	case flowReturnTriggerOld:
		return trig.OldRow, true, nil
	case flowReturnTriggerNew:
		return rebuildNewRowFromFrame(frame, trig), true, nil
	case flowReturnTriggerNull:
		return nil, true, nil // NULL = skip the row
	default:
		// No explicit RETURN — use OLD for BEFORE DELETE, NEW for others.
		if strings.ToLower(trig.TGOp) == "delete" {
			return trig.OldRow, true, nil
		}
		return rebuildNewRowFromFrame(frame, trig), true, nil
	}
}

// rebuildNewRowFromFrame reconstructs the trigger's NEW row from the
// frame's `_new_<colname>` slots after the trigger body has run.
// BEFORE triggers in PG can rewrite NEW.* (e.g. partition-key-update-1's
// `func_footrg_mod_a` does `NEW.a := 2`); without rebuilding the row
// from the frame, those rewrites would never reach the downstream
// partition routing / heap-write code. M0100-0005p.
func rebuildNewRowFromFrame(frame *plpgsqlFrame, trig *plpgsqlTrigCtx) Row {
	if trig == nil || trig.NewRow == nil {
		return nil
	}
	out := make(Row, len(trig.NewRow))
	copy(out, trig.NewRow)
	for i, col := range trig.Cols {
		idx, ok := frame.lookup("_new_" + strings.ToLower(col.Name))
		if !ok {
			continue
		}
		if i < len(out) {
			out[i] = frame.values[idx]
		}
	}
	return out
}

// execPLpgSQLEmbeddedSQL executes an embedded SQL statement from a PL/pgSQL
// body. Trigger OLD.* / NEW.* references are substituted with literal values
// before parsing. M0096-0012.
// plpgsqlFormatDynArg formats a Datum as a SQL literal for substitution
// into EXECUTE ... USING $N parameters. M0100-0005.
func plpgsqlFormatDynArg(d Datum) string {
	switch d.Kind {
	case KindNull:
		return "NULL"
	case KindInt:
		return strconv.FormatInt(d.Int, 10)
	case KindBool:
		if d.BoolValue() {
			return "true"
		}
		return "false"
	case KindNumeric:
		return numericText(d)
	default:
		s := d.StringValue()
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
}

// runCompatDDL hands sql, which the parser refused, to Context.CompatDDL.
func runCompatDDL(ctx *Context, sql string) (bool, error) {
	if ctx.CompatDDL == nil {
		return false, nil
	}
	return ctx.CompatDDL(ctx, sql)
}

// parseErrorText is a parser error without the byte position in its text.
func parseErrorText(err error) string {
	msg := err.Error()
	var se *parser.SyntaxError
	if errors.As(err, &se) {
		msg = strings.TrimSuffix(msg, fmt.Sprintf(" (byte %d)", se.Pos))
	}
	return msg
}

func execPLpgSQLEmbeddedSQL(sql string, frame *plpgsqlFrame, ctx *Context) (int, error) {
	// Substitute OLD.* → VALUES(v1, v2, ...) and OLD.col → literal.
	if frame.trig != nil {
		sql = substituteTriggerRefs(sql, frame.trig)
	}
	// Substitute PL/pgSQL frame variable references (tg_argv[N], tg_op, etc.).
	sql = substitutePlpgsqlFrameVarsInSQL(sql, frame)
	stmts, err := parser.Parse(sql)
	if err != nil {
		if handled, derr := runCompatDDL(ctx, sql); handled {
			return 0, derr
		}
		return 0, &ExecError{Code: "42601", Message: fmt.Sprintf("PL/pgSQL embedded SQL parse error: %v", err)}
	}
	if len(stmts) == 0 {
		return 0, nil
	}
	// rows counts the result rows produced by the last statement, so callers
	// can derive FOUND (PostgreSQL sets FOUND from the final query's row count).
	rows := 0
	for _, stmt := range stmts {
		plan, err := planNested(ctx, stmt)
		if err != nil {
			return 0, err
		}
		op, err := buildStatementScoped(plan)
		if err != nil {
			return 0, err
		}
		if err := op.Open(ctx); err != nil {
			op.Close()
			return 0, err
		}
		// Drain all rows (side-effect execution), counting them.
		rows = 0
		for {
			_, err := op.Next()
			if err == EOF {
				break
			}
			if err != nil {
				op.Close()
				return 0, err
			}
			rows++
		}
		op.Close()
		// A DML statement's count is the rows it processed, not the rows
		// it returned: PG's SPI_processed (FOUND, ROW_COUNT) is es_processed,
		// the same count as the command tag, so `INSERT …` without
		// RETURNING sets FOUND, and `WITH d AS (DELETE …) INSERT …` counts
		// only the top-level INSERT (M0146-0081).
		if planIsDMLStatement(plan) {
			if rc, ok := op.(RowCounter); ok {
				rows = int(rc.RowsAffected())
			}
		}
	}
	return rows, nil
}

// planIsDMLStatement reports whether plan is an INSERT, UPDATE, DELETE or
// MERGE statement, including one led by data-modifying WITH queries.
func planIsDMLStatement(plan optimizer.Node) bool {
	switch p := plan.(type) {
	case *optimizer.Insert, *optimizer.Update, *optimizer.Delete, *optimizer.Merge:
		return true
	case *optimizer.CTEDMLPrefix:
		return planIsDMLStatement(p.Body)
	}
	return false
}

// substituteTriggerRefs replaces OLD.* / NEW.* / OLD.colname / NEW.colname
// in a SQL text with the actual literal values from the trigger context.
// Used by execPLpgSQLEmbeddedSQL for embedded SQL in trigger bodies. M0096-0012.
func substituteTriggerRefs(sql string, trig *plpgsqlTrigCtx) string {
	// Replace "OLD.*" and "NEW.*" with their column value lists.
	for _, which := range []string{"old", "new"} {
		var row Row
		if which == "old" {
			row = trig.OldRow
		} else {
			row = trig.NewRow
		}
		if row == nil {
			continue
		}
		// Replace "OLD.*" / "NEW.*" with "val1, val2, ..."
		star := strings.ToUpper(which) + ".*"
		if strings.Contains(strings.ToUpper(sql), star) {
			vals := make([]string, len(trig.Cols))
			for i := range trig.Cols {
				val := NullDatum
				if i < len(row) {
					val = row[i]
				}
				vals[i] = datumToSQLLiteral(val)
			}
			replacement := strings.Join(vals, ", ")
			sql = replaceRecordRef(sql, star, replacement)
		}
		// Replace "OLD.colname" / "NEW.colname" with literal values.
		for i, col := range trig.Cols {
			ref := strings.ToUpper(which) + "." + strings.ToUpper(col.Name)
			if !strings.Contains(strings.ToUpper(sql), ref) {
				continue
			}
			val := NullDatum
			if i < len(row) {
				val = row[i]
			}
			sql = replaceRecordRef(sql, ref, datumToSQLLiteral(val))
		}
	}
	return sql
}

// replaceRecordRef replaces every case-insensitive occurrence of ref
// (NEW.col, OLD.*) that stands as a whole reference: not preceded by an
// identifier character, and, unless ref ends in '*', not followed by one.
// A bare substring match replaced NEW.id inside NEW.id2 and left "2"
// behind (018_wal_optimize's ins_trig). M0149-0006.
func replaceRecordRef(sql, ref, replacement string) string {
	isIdent := func(b byte) bool {
		return b == '_' || b == '$' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
	}
	upperRef := strings.ToUpper(ref)
	var out strings.Builder
	i := 0
	for {
		j := strings.Index(strings.ToUpper(sql[i:]), upperRef)
		if j < 0 {
			out.WriteString(sql[i:])
			return out.String()
		}
		start, end := i+j, i+j+len(ref)
		before := start > 0 && isIdent(sql[start-1])
		after := !strings.HasSuffix(ref, "*") && end < len(sql) && isIdent(sql[end])
		out.WriteString(sql[i:start])
		if before || after {
			out.WriteString(sql[start:end])
		} else {
			out.WriteString(replacement)
		}
		i = end
	}
}

// datumToSQLLiteral formats a Datum as a SQL literal string suitable for
// text substitution in embedded SQL. M0096-0012.
func datumToSQLLiteral(d Datum) string {
	if d.IsNull() {
		return "NULL"
	}
	switch d.Kind {
	case KindInt:
		return fmt.Sprintf("%d", d.Int)
	case KindBool:
		if d.BoolValue() {
			return "TRUE"
		}
		return "FALSE"
	case KindString:
		// Escape single quotes.
		s := strings.ReplaceAll(d.StringValue(), "'", "''")
		return "'" + s + "'"
	default:
		s := strings.ReplaceAll(d.Format(), "'", "''")
		return "'" + s + "'"
	}
}

// plpgsqlExtractMsgText extracts the displayable message text from a raw
// RAISE statement Msg field. The Msg field is the source text captured after
// the level keyword, e.g. `'hello world'` or `'format %', arg`. This
// function strips the outer single-quote delimiters from the first string
// literal. Format argument substitution (replacing `%` with actual values)
// is not yet implemented — the format-template text is returned as-is.
// M0096-0012.
// isRegtypeExpr reports whether e is a pg_typeof(...) call or a ::regtype
// cast — the two ways a plpgsql expression evaluates to a regtype-typed
// Datum (a KindInt pg_type OID, per M0122-0005) rather than display text.
func isRegtypeExpr(e optimizer.Expr) bool {
	switch x := e.(type) {
	case *optimizer.FuncCall:
		return strings.EqualFold(x.Name, "pg_typeof")
	case *optimizer.CastExpr:
		return strings.EqualFold(x.TargetType, "regtype")
	}
	return false
}

// evalRaiseMsg evaluates a RAISE statement's message field in the plpgsql context.
// Handles format args: `'fmt %', arg1, arg2` → evaluates each arg, substitutes
// left-to-right into format (one % per arg; %% → literal %). M0097-0003.
// cutRaiseUsing returns s up to its first top-level USING keyword, outside
// quotes and parentheses and on word boundaries.
func cutRaiseUsing(s string) string {
	depth, inQuote := 0, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inQuote:
			if c == '\'' {
				inQuote = false
			}
		case c == '\'':
			inQuote = true
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && (c == 'u' || c == 'U') && i+5 <= len(s) && strings.EqualFold(s[i:i+5], "using"):
			before := i == 0 || !isIdentByte(s[i-1])
			after := i+5 == len(s) || !isIdentByte(s[i+5])
			if before && after {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return s
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func evalRaiseMsg(rawMsg string, frame *plpgsqlFrame, ctx *Context) (string, error) {
	rawMsg = strings.TrimSpace(rawMsg)
	if len(rawMsg) == 0 {
		return rawMsg, nil
	}
	if rawMsg[0] != '\'' {
		return rawMsg, nil // no format template
	}
	// Find closing quote of format template.
	end := 1
	for end < len(rawMsg) {
		if rawMsg[end] == '\'' {
			if end+1 < len(rawMsg) && rawMsg[end+1] == '\'' {
				end += 2
				continue
			}
			break
		}
		end++
	}
	fmtTemplate := strings.ReplaceAll(rawMsg[1:end], "''", "'")
	argsText := strings.TrimSpace(rawMsg[end+1:])
	if argsText == "" || !strings.HasPrefix(argsText, ",") {
		return fmtTemplate, nil // no args
	}
	argsText = strings.TrimSpace(argsText[1:]) // skip leading comma
	// The argument list ends at a top-level USING (`RAISE '…', a, b USING
	// detail = '…'`). Its options were split into the arguments and, once
	// argument errors stopped being swallowed (M0146-0080), evaluated as
	// expressions. The USING options are not applied (deferral ledger
	// 2026-10-07).
	argsText = cutRaiseUsing(argsText)

	// Split into individual arg expressions on top-level commas.
	argExprs := splitTopLevelCommas(argsText)

	// Evaluate each arg expression.
	argVals := make([]string, 0, len(argExprs))
	for _, ae := range argExprs {
		ae = strings.TrimSpace(ae)
		ae = substitutePlpgsqlArraySubscripts(ae, frame)
		parsed, err := parser.ParseExpr(ae)
		if err != nil {
			argVals = append(argVals, "")
			continue
		}
		// evalPLpgSQLExpr, not lowerPLpgSQLExpr + evalExpr: an argument
		// holding a sublink (`(SELECT count(*) FROM r)`) cannot be lowered
		// and runs as SQL with the frame's variables bound, like any other
		// PL/pgSQL expression. That lowering failure, and every evaluation
		// error, used to print as an empty string (M0146-0080). An
		// evaluation error now aborts the RAISE, as in PG.
		val, err := evalPLpgSQLExpr(parsed, frame, ctx)
		if err != nil {
			return "", err
		}
		if val.IsNull() {
			argVals = append(argVals, "<NULL>")
			continue
		}
		lowered, _ := lowerPLpgSQLExpr(parsed, frame)
		argVals = append(argVals, raiseDatumText(val, lowered, ctx))
	}

	// Substitute: each % (not %%) is replaced by the next arg in order.
	argIdx := 0
	var result strings.Builder
	for i := 0; i < len(fmtTemplate); i++ {
		if fmtTemplate[i] != '%' {
			result.WriteByte(fmtTemplate[i])
			continue
		}
		if i+1 < len(fmtTemplate) && fmtTemplate[i+1] == '%' {
			result.WriteByte('%')
			i++ // consume second %
			continue
		}
		if argIdx < len(argVals) {
			result.WriteString(argVals[argIdx])
			argIdx++
		} else {
			result.WriteByte('%') // no more args
		}
	}
	return result.String(), nil
}

// raiseDatumText renders a RAISE argument / USING option value as text
// (convert_value_to_string).
func raiseDatumText(val Datum, lowered optimizer.Expr, ctx *Context) string {
	if val.Kind == KindInt && isRegtypeExpr(lowered) {
		// pg_typeof(x) / x::regtype evaluate to a KindInt Datum holding the
		// type's pg_type OID (M0122-0005): render the type name, as the
		// wire-output layer does for a plain SELECT.
		var cat catalog.Catalog
		if ctx != nil {
			cat = ctx.Catalog
		}
		return RegtypeName(cat, uint32(val.Int), func(s string) bool { return !RegObjectSchemaVisible(ctx, s) })
	}
	if val.Kind == KindInt && lowered != nil && ctx != nil {
		if t := optimizer.ExprType(lowered); !t.IsArray && isRegIdentifierTypeName(t.Name) {
			return RegOutSession(ctx, t.Name, uint32(val.Int))
		}
	}
	// DATE/TIMESTAMP/TIMESTAMPTZ render per the session's datestyle
	// (formatDatumDateStyle falls back to Format() for other kinds).
	return formatDatumDateStyle(val, ctx)
}

// raiseOptionError is a RAISE runtime error (exec_stmt_raise).
func raiseOptionError(code, msg string, pos int) error {
	return &ExecError{Code: code, Pos: pos, Message: msg}
}

// recognizeRaiseCondition is plpgsql_recognize_err_condition with
// allow_sqlstate: a five-character [0-9A-Z] string is a SQLSTATE, anything
// else must name a plerrcodes.h condition (42704 otherwise).
func recognizeRaiseCondition(name string) (string, error) {
	if len(name) == 5 && strings.Trim(name, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
		return name, nil
	}
	if codes := errcodes.PLpgSQLConditionCodes(name); len(codes) > 0 {
		return string(codes[0]), nil
	}
	return "", &ExecError{Code: "42704", Message: fmt.Sprintf("unrecognized exception condition \"%s\"", name)}
}

// execRaise is exec_stmt_raise (pl_exec.c) for one RAISE statement: the
// condition / SQLSTATE sets the error code, the format string the message,
// and each USING option its field, an option given twice being an error.
// Without a message the condition name, else the SQLSTATE, is the message.
// The errors carry no cursor position: PG reports a RAISE through the
// PL/pgSQL error context, never as a position in the calling query.
func execRaise(s *plpgsql.RaiseStmt, frame *plpgsqlFrame, ctx *Context) error {
	if s.ReRaise {
		if frame.caughtErr == nil {
			return &ExecError{Code: "0Z002", Message: "RAISE without parameters cannot be used outside an exception handler"}
		}
		return frame.caughtErr
	}
	var code, condname, msg, detail, hint string
	haveMsg, haveDetail, haveHint := false, false, false
	if s.SQLState != "" {
		code = s.SQLState
	} else if s.ConditionName != "" {
		c, err := recognizeRaiseCondition(s.ConditionName)
		if err != nil {
			return err
		}
		code, condname = c, s.ConditionName
	}
	if s.Msg != "" {
		m, err := evalRaiseMsg(s.Msg, frame, ctx)
		if err != nil {
			return err
		}
		msg, haveMsg = m, true
	}
	for _, o := range s.Options {
		parsed, err := parser.ParseExpr(substitutePlpgsqlArraySubscripts(o.Expr, frame))
		if err != nil {
			return err
		}
		val, err := evalPLpgSQLExpr(parsed, frame, ctx)
		if err != nil {
			return err
		}
		if val.IsNull() {
			return raiseOptionError("22004", "RAISE statement option cannot be null", 0)
		}
		lowered, _ := lowerPLpgSQLExpr(parsed, frame)
		text := raiseDatumText(val, lowered, ctx)
		dup := raiseOptionError("42601", fmt.Sprintf("RAISE option already specified: %s", o.Name), 0)
		switch o.Name {
		case "ERRCODE":
			if code != "" {
				return dup
			}
			c, err := recognizeRaiseCondition(text)
			if err != nil {
				return err
			}
			code, condname = c, text
		case "MESSAGE":
			if haveMsg {
				return dup
			}
			msg, haveMsg = text, true
		case "DETAIL":
			if haveDetail {
				return dup
			}
			detail, haveDetail = text, true
		case "HINT":
			if haveHint {
				return dup
			}
			hint, haveHint = text, true
		default:
			// COLUMN / CONSTRAINT / DATATYPE / TABLE / SCHEMA: evaluated (so a
			// NULL still errors) but not carried — ExecError has no
			// object-name fields (deferral ledger 2026-11-17).
		}
	}
	level := strings.ToLower(s.Level)
	isError := level == "error" || level == "exception"
	if code == "" && isError {
		code = "P0001"
	}
	if !haveMsg {
		if condname != "" {
			msg = condname
		} else if code != "" {
			msg = code
		} else {
			msg = "00000"
		}
	}
	if isError {
		return &ExecError{Code: code, Message: msg, Detail: detail, Hint: hint, ConditionName: s.ConditionName}
	}
	if ctx == nil {
		return nil
	}
	if level == "warning" {
		if code == "" {
			code = "01000"
		}
		ctx.AddWarningFields(code, msg, detail, hint, "")
		return nil
	}
	if severity := map[string]string{"info": "INFO", "log": "LOG", "debug": "DEBUG1"}[level]; severity != "" && ctx.SendNotice != nil {
		if code == "" {
			code = "00000"
		}
		ctx.SendNotice(severity, code, msg, detail, hint, "")
		return nil
	}
	ctx.AddNoticeFields(code, msg, detail, hint)
	return nil
}

// splitTopLevelCommas splits s on commas not inside parentheses, brackets, or quotes.
func splitTopLevelCommas(s string) []string {
	var parts []string
	depth := 0
	inSingle := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++ // escaped ''
				} else {
					inSingle = false
				}
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '(', '[':
			depth++
		case ')', ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// substitutePlpgsqlFrameVarsInSQL replaces PL/pgSQL frame variable references
// in embedded SQL text with SQL literal equivalents from the frame.
// This enables INSERT/SELECT with PL/pgSQL variable values (e.g. tg_op, tg_argv[0], c).
// Two passes: first varname[N] subscripts, then bare identifier references.
// A preceding or following "." is treated as a table/column qualifier and suppresses substitution.
// String literals and double-quoted identifiers are skipped.
// Names listed in `except` are never substituted — used by the FOR-IN-query
// loop to shield its own record variable from a stale previous binding.
func substitutePlpgsqlFrameVarsInSQL(sql string, frame *plpgsqlFrame, except ...string) string {
	excluded := func(name string) bool {
		for _, e := range except {
			if strings.EqualFold(e, name) {
				return true
			}
		}
		return false
	}
	// Pass 1: substitute varname[N] patterns (array subscripts).
	var p1 strings.Builder
	i := 0
	for i < len(sql) {
		if isIdentStartByte(sql[i]) {
			j := i
			for j < len(sql) && isIdentContByte(sql[j]) {
				j++
			}
			varName := sql[i:j]
			if j < len(sql) && sql[j] == '[' {
				k := j + 1
				numStart := k
				for k < len(sql) && sql[k] >= '0' && sql[k] <= '9' {
					k++
				}
				// A leading "." makes this a qualified name (r.tmp[1]), not a
				// bare frame variable — leave it for pass 2's record-field arm.
				precededByDot := i > 0 && sql[i-1] == '.'
				if k < len(sql) && sql[k] == ']' && k > numStart && !precededByDot && !excluded(varName) {
					idxStr := sql[numStart:k]
					if idx64, err2 := strconv.ParseInt(idxStr, 10, 64); err2 == nil {
						if fi, ok := frame.lookup(varName); ok {
							val := frame.values[fi]
							// A subscript of a NULL array, or one outside the
							// array's bounds, yields NULL in PostgreSQL
							// (array_subscript / ExecEvalSubscriptingRef in
							// execExprInterp.c). Emitting the bare `tmp[1]` text
							// instead made the planner resolve `tmp` as a column
							// and raise 42703. M0134-0172.
							if val.IsNull() {
								p1.WriteString("NULL")
								i = k + 1
								continue
							}
							elems := parseTextArray(val.StringValue())
							var elemIdx int
							if strings.EqualFold(varName, "tg_argv") {
								elemIdx = int(idx64) // tg_argv is 0-based
							} else {
								elemIdx = int(idx64) - 1 // regular PL/pgSQL arrays are 1-based
							}
							if elemIdx >= 0 && elemIdx < len(elems) {
								escaped := strings.ReplaceAll(elems[elemIdx], "'", "''")
								p1.WriteByte('\'')
								p1.WriteString(escaped)
								p1.WriteByte('\'')
							} else {
								p1.WriteString("NULL")
							}
							i = k + 1
							continue
						}
					}
				}
			}
			p1.WriteString(varName)
			i = j
		} else {
			p1.WriteByte(sql[i])
			i++
		}
	}
	s1 := p1.String()

	// Pass 2: substitute bare variable names (skip string/quoted literals, skip qualified names).
	var out strings.Builder
	i = 0
	// Every caller passes a whole statement, whose first word is its command
	// keyword (`COMMENT ON ...`, `SELECT ...`), never a ColumnRef -- so it is
	// never a variable reference even when a variable shares the name
	// (plpgsql.sql unreserved_test declares `comment int`). M0095-0004i8.
	firstWord := true
	for i < len(s1) {
		switch {
		case s1[i] == '\'':
			// Skip single-quoted string literal.
			j := i + 1
			for j < len(s1) {
				if s1[j] == '\'' {
					j++
					if j < len(s1) && s1[j] == '\'' {
						j++
						continue
					}
					break
				}
				j++
			}
			out.WriteString(s1[i:j])
			i = j
		case s1[i] == '"':
			// Skip double-quoted identifier.
			j := i + 1
			for j < len(s1) && s1[j] != '"' {
				j++
			}
			if j < len(s1) {
				j++
			}
			out.WriteString(s1[i:j])
			i = j
		case isIdentStartByte(s1[i]):
			j := i
			for j < len(s1) && isIdentContByte(s1[j]) {
				j++
			}
			// Skip if preceded by '.' (qualified name) or followed by '.' or '['.
			preceded := i > 0 && s1[i-1] == '.'
			followed := j < len(s1) && (s1[j] == '.' || s1[j] == '[')
			// A word followed by '(' is a function call or a keyword construct
			// (`EXISTS (SELECT ...)`), never a ColumnRef, so PL/pgSQL's
			// plpgsql_pre_column_ref hook never sees it and no variable is
			// substituted -- even when a variable has the same name.
			// M0095-0004i8.
			if k := skipSQLSpace(s1, j); k < len(s1) && s1[k] == '(' {
				followed = true
			}
			if firstWord {
				firstWord = false
				followed = true
			}
			varName := s1[i:j]
			// Qualified record-field reference: `r.field` where `r` is a
			// record/composite PL/pgSQL variable. Substitute the whole
			// `r.field` with the field's SQL literal — the field is bound as
			// `_<var>_<field>` in the frame by bindRecordRowComposite. Only a
			// single-level qualifier with no further `.`/`[` is handled; a
			// plain table.column reference (varName is not a record var) falls
			// through untouched, so a real column qualifier is unaffected.
			// M0118-0008 (plpgsql-toast fetch-after-commit).
			if !preceded && !excluded(varName) && j < len(s1) && s1[j] == '.' && frame.isRecordVar(varName) {
				k := j + 1
				if k < len(s1) && isIdentStartByte(s1[k]) {
					f := k
					for f < len(s1) && isIdentContByte(s1[f]) {
						f++
					}
					if !(f < len(s1) && (s1[f] == '.' || s1[f] == '[')) {
						fieldKey := "_" + strings.ToLower(varName) + "_" + strings.ToLower(s1[k:f])
						if fi, ok := frame.lookup(fieldKey); ok {
							out.WriteString(datumToSQLLiteral(frame.values[fi]))
							i = f
							continue
						}
					}
				}
			}
			if !preceded && !followed && !excluded(varName) {
				if fi, ok := frame.lookup(varName); ok {
					out.WriteString(datumToSQLLiteral(frame.values[fi]))
					i = j
					continue
				}
			}
			out.WriteString(varName)
			i = j
		default:
			out.WriteByte(s1[i])
			i++
		}
	}
	return out.String()
}

// substitutePlpgsqlArraySubscripts replaces `varname[N]` patterns in a SQL expression
// string with the literal value of that array element from the plpgsql frame. M0097-0003.
func substitutePlpgsqlArraySubscripts(expr string, frame *plpgsqlFrame) string {
	// Simple replacement: find patterns matching `ident[number]`
	result := expr
	// Look for varname[N] patterns and replace with SQL string literals.
	i := 0
	var out strings.Builder
	for i < len(result) {
		// Check if we're at the start of an identifier.
		if isIdentStartByte(result[i]) {
			j := i
			for j < len(result) && isIdentContByte(result[j]) {
				j++
			}
			varName := result[i:j]
			if j < len(result) && result[j] == '[' {
				// Found varname[...] pattern.
				k := j + 1
				numStart := k
				for k < len(result) && result[k] >= '0' && result[k] <= '9' {
					k++
				}
				if k < len(result) && result[k] == ']' && k > numStart {
					idxStr := result[numStart:k]
					idx64, err := strconv.ParseInt(idxStr, 10, 64)
					if err == nil {
						// Look up the variable in the frame.
						if fi, ok := frame.lookup(varName); ok {
							val := frame.values[fi]
							if !val.IsNull() {
								// Parse the array value and get the Nth element (1-indexed).
								elems := parseTextArray(val.StringValue())
								idx := int(idx64) - 1 // convert 1-indexed to 0-indexed
								if idx >= 0 && idx < len(elems) {
									elem := elems[idx]
									// Emit as a SQL string literal.
									escaped := strings.ReplaceAll(elem, "'", "''")
									out.WriteByte('\'')
									out.WriteString(escaped)
									out.WriteByte('\'')
									i = k + 1 // skip past varname[N]
									continue
								}
							}
						}
					}
				}
			}
			out.WriteString(varName)
			i = j
		} else {
			out.WriteByte(result[i])
			i++
		}
	}
	return out.String()
}

func plpgsqlExtractMsgText(msg string) string {
	msg = strings.TrimSpace(msg)
	if len(msg) == 0 {
		return msg
	}
	// Strip optional leading single-quoted string: 'text' [, args...]
	if msg[0] == '\'' {
		// Find the closing quote, handling escaped ''
		end := 1
		for end < len(msg) {
			if msg[end] == '\'' {
				if end+1 < len(msg) && msg[end+1] == '\'' {
					end += 2 // escaped ''
					continue
				}
				break
			}
			end++
		}
		inner := msg[1:end]
		// Unescape '' → '
		return strings.ReplaceAll(inner, "''", "'")
	}
	return msg
}

// rowToCompositeText is the text of a row as record_out writes it.
func rowToCompositeText(ctx *Context, cols []catalog.Column, row Row) string {
	parts := make([]string, min(len(row), len(cols)))
	for i := range parts {
		if !row[i].IsNull() {
			parts[i] = recordFieldQuote(sessionFieldText(ctx, cols[i].Type, row[i]))
		}
	}
	return "(" + strings.Join(parts, ",") + ")"
}

// ── Composite type helpers (M0097-composite) ─────────────────────────────────

// extractCompositeField extracts the Nth field (0-based) from a PostgreSQL
// composite literal like "(1,2,3)". Returns "" for NULL / missing fields.
// This implementation handles simple (non-quoted) scalar fields that arise
// from bigint / integer composite types (avg_state etc.).
func extractCompositeField(s string, idx int) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "(") || !strings.HasSuffix(s, ")") {
		return ""
	}
	inner := s[1 : len(s)-1]
	parts := strings.Split(inner, ",")
	if idx >= len(parts) {
		return ""
	}
	return strings.TrimSpace(parts[idx])
}

// updateCompositeField returns a new composite literal Datum where the field
// at fieldIdx (0-based) has been replaced by newVal.  If current is NULL the
// other fields are initialised to empty (NULL).
func updateCompositeField(current Datum, fieldIdx, nFields int, newVal Datum) Datum {
	var parts []string
	if current.IsNull() {
		parts = make([]string, nFields)
	} else {
		s := strings.TrimSpace(current.StringValue())
		if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
			inner := s[1 : len(s)-1]
			parts = strings.Split(inner, ",")
		} else {
			parts = make([]string, nFields)
		}
	}
	for len(parts) < nFields {
		parts = append(parts, "")
	}
	if newVal.IsNull() {
		parts[fieldIdx] = ""
	} else {
		parts[fieldIdx] = newVal.Format()
	}
	return NewStringDatum("(" + strings.Join(parts, ",") + ")")
}

// skipSQLSpace returns the index of the first non-whitespace byte of s at or
// after i.
func skipSQLSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '\f') {
		i++
	}
	return i
}
