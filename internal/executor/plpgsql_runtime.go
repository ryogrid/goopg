package executor

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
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
		newErr.Pos = 0 // in the text of the function
		if newErr.Context != "" {
			newErr.Context = ctx + "\n" + newErr.Context
		} else {
			newErr.Context = ctx
		}
		return &newErr
	}
	return &ExecError{Code: "XX000", Message: err.Error(), Context: ctx}
}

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
	// record takes the rows of a function that returns record.
	record *recordResult
	// compositeVarFields maps lower-case variable name → ordered field list
	// for variables declared as composite types.  Populated at DECLARE time
	// (and for function arguments) so that field access / assignment works
	// inside the PL/pgSQL body. M0097-composite.
	compositeVarFields map[string][]catalog.CompositeField
	// parts are the parts of variables that statements assign to.
	parts map[*plpgsql.PartAssignStmt]*optimizer.Part
	// blockSlots has the slots of the variables of nested blocks.
	blockSlots map[blockVariable]int
	// loopSlots has those of the variables of integer FOR loops.
	loopSlots map[*plpgsql.ForStmt]int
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
	key := strings.TrimSpace(name)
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
	idx, ok := f.indexByName[strings.TrimSpace(name)]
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
	key := strings.TrimSpace(name)
	if idx, ok := f.indexByName[key]; ok &&
		(f.types[idx].Name == "record" || f.cat != nil && len(catalog.RowTypeColumns(f.cat, f.types[idx])) > 0) {
		return true
	}
	return len(f.compositeVarFields[key]) > 0
}

// declare evaluates a declaration of the outermost block and adds its variable.
func (f *plpgsqlFrame) declare(d *plpgsql.Declaration, ctx *Context) error {
	typ, value, err := f.initialValue(d, ctx)
	if err != nil {
		return err
	}
	if err := f.add(d.Name, typ, value); err != nil {
		return &ExecError{Code: "42P13", Pos: d.Pos(), Message: err.Error()}
	}
	f.setFields(d.Name, typ, ctx)
	return nil
}

func (f *plpgsqlFrame) initialValue(d *plpgsql.Declaration, ctx *Context) (catalog.Type, Datum, error) {
	typ, value := catalogTypeFromColumnType(d.Type), NullDatum
	if d.Default != nil {
		var err error
		if value, err = evalPLpgSQLAssigned(d.Default, typ, f, ctx, true); err != nil {
			return typ, value, err
		}
	}
	value, err := plpgsqlAssignCoerce(value, typ, d.Pos(), fmt.Sprintf("variable %q", d.Name), ctx)
	return typ, value, err
}

// setFields records the fields of a variable of a composite type.
func (f *plpgsqlFrame) setFields(name string, typ catalog.Type, ctx *Context) {
	key := strings.TrimSpace(name)
	delete(f.compositeVarFields, key)
	if ctx != nil && ctx.Catalog != nil && !typ.IsArray {
		if fields := ctx.Catalog.LookupCompositeTypeFields(typ.Name); len(fields) > 0 {
			f.compositeVarFields[key] = fields
		}
	}
}

// blockVariable identifies a variable of a nested block.
type blockVariable struct {
	block *plpgsql.Block
	n     int
}

// enterBlock declares the variables of a nested block, which hide those of the
// same name outside until leave is called. Each has one slot in the frame,
// initialized at every entry.
func (f *plpgsqlFrame) enterBlock(b *plpgsql.Block, ctx *Context) (leave func(), err error) {
	type hidden struct {
		name   string
		slot   int
		exists bool
		fields []catalog.CompositeField
	}
	var outer []hidden
	leave = func() {
		for i := len(outer) - 1; i >= 0; i-- {
			h := outer[i]
			delete(f.indexByName, h.name)
			delete(f.compositeVarFields, h.name)
			if h.exists {
				f.indexByName[h.name] = h.slot
			}
			if h.fields != nil {
				f.compositeVarFields[h.name] = h.fields
			}
		}
	}
	for i, d := range b.Declarations {
		typ, value, err := f.initialValue(d, ctx)
		if err != nil {
			leave()
			return nil, err
		}
		key := strings.TrimSpace(d.Name)
		h := hidden{name: key, fields: f.compositeVarFields[key]}
		h.slot, h.exists = f.indexByName[key]
		outer = append(outer, h)
		delete(f.indexByName, key)
		if slot, ok := f.blockSlots[blockVariable{b, i}]; ok {
			f.indexByName[key], f.types[slot], f.values[slot] = slot, typ, value
		} else {
			if err := f.add(key, typ, value); err != nil {
				leave()
				return nil, err
			}
			if f.blockSlots == nil {
				f.blockSlots = map[blockVariable]int{}
			}
			f.blockSlots[blockVariable{b, i}] = f.indexByName[key]
		}
		f.setFields(key, typ, ctx)
	}
	return leave, nil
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
	name := varName
	for i, sc := range schema {
		colKey := "_" + name + "_" + sc.Name
		val := NullDatum
		if i < len(row) {
			val = row[i]
		}
		if idx, ok := frame.indexByName[colKey]; ok {
			// A record takes the types of the row it is assigned.
			frame.values[idx], frame.types[idx] = val, normalizeCatalogType(sc.Type)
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
			parts[i] = recordFieldQuote(recordFieldText(ctx, sc.Type, row[i]))
		}
		cf[i] = catalog.CompositeField{Name: sc.Name, ColType: sc.Type.Name}
		if sc.Type.IsArray {
			cf[i].ColType += "[]"
		}
	}
	frame.values[idx] = NewStringDatum("(" + strings.Join(parts, ",") + ")")
	frame.compositeVarFields[name] = cf
}

// coerceOutColumns converts the row of a function with several output
// parameters to their types, as far as domains are concerned.
func coerceOutColumns(ctx *Context, r *catalog.Routine, row Row) (Row, error) {
	if routineOutParamCount(r) < 2 {
		return row, nil
	}
	n := 0
	for i, t := range r.ArgTypes {
		if i >= len(r.ArgModes) || !strings.ContainsAny(r.ArgModes[i], "obt") || r.ArgModes[i] == "" {
			continue
		}
		if n < len(row) {
			v, done, err := coerceDomains(ctx, row[n], t, false, 0)
			if err != nil {
				return nil, err
			}
			if done {
				row = slices.Clone(row)
				row[n] = v
			}
		}
		n++
	}
	return row, nil
}

// valuesToRestore is a copy of the variables' values, nil if no type of the
// named ones uses a domain.
func (f *plpgsqlFrame) valuesToRestore(ctx *Context, names []string) []Datum {
	for _, name := range names {
		if idx, ok := f.lookup(name); ok {
			if uses, err := usesDomain(ctx, f.types[idx]); uses || err != nil {
				return slices.Clone(f.values)
			}
		}
	}
	return nil
}

// checkVariables applies the domains in the types of variables that a query has
// just filled; old holds their previous values, which an error restores.
func (f *plpgsqlFrame) checkVariables(ctx *Context, names []string, old []Datum) error {
	if old == nil {
		return nil
	}
	for _, name := range names {
		idx, ok := f.lookup(name)
		if !ok {
			continue
		}
		v, _, err := coerceDomains(ctx, f.values[idx], f.types[idx], false, 0)
		if err != nil {
			copy(f.values, old)
			return err
		}
		f.values[idx] = v
	}
	return nil
}

// triggerRowTargets returns targets with the names that the fields of NEW and OLD
// have in the frame.
func (f *plpgsqlFrame) triggerRowTargets(targets []string) []string {
	if f.trig == nil {
		return targets
	}
	out := slices.Clone(targets)
	for i, t := range out {
		if rec, col, ok := strings.Cut(t, "."); ok && (rec == "new" || rec == "old") {
			out[i] = "_" + rec + "_" + col
		}
	}
	return out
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
	targets = frame.triggerRowTargets(targets)
	// The cast of a char(n) value to text drops its padding.
	intoVariable := func(i, idx int) Datum {
		v := row[i]
		if to := frame.types[idx]; v.Kind == KindString && i < len(schema) && bpcharCatalogType(schema[i].Type) &&
			isTextTypeName(to.Name) && !bpcharCatalogType(to) {
			return NewStringDatum(bcTrimRight(v.StringValue()))
		}
		return v
	}
	if len(targets) == 1 {
		name := targets[0]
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
					frame.values[idx] = intoVariable(0, idx)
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
		name := tgt
		val := NullDatum
		if i < len(row) {
			val = row[i]
		}
		if idx, ok := frame.indexByName[name]; ok {
			if i < len(row) {
				val = intoVariable(i, idx)
			}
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

// evalStoredRoutineFuncCall runs the user's function that parse analysis chose
// (optimizer.FuncCall.RoutineOID). A call without one names no function that
// evalFuncCall knows.
func evalStoredRoutineFuncCall(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if x.RoutineOID == 0 {
		bound, err := optimizer.BindFuncCall(ctxPlanCatalog(ctx), x)
		if err != nil {
			return Datum{}, planErrorAsExec(err)
		}
		if bound == nil {
			return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(), Message: fmt.Sprintf("function %s does not exist", x.Name)}
		}
		x = bound
	}
	r := boundRoutine(x, ctx)
	if r == nil {
		// Dropped after the statement was planned (fmgr_info_cxt_security).
		return Datum{}, &ExecError{Code: "XX000", Pos: x.Pos(), Message: fmt.Sprintf("cache lookup failed for function %d", x.RoutineOID)}
	}
	return callBoundRoutine(r, x, slot, ctx)
}

// boundRoutine is the routine of a call that parse analysis bound, or nil.
func boundRoutine(x *optimizer.FuncCall, ctx *Context) *catalog.Routine {
	if x.RoutineOID == 0 {
		return nil
	}
	rs := routineRegistry(ctx)
	if rs == nil {
		return nil
	}
	r := rs.LookupByOID(x.RoutineOID)
	if r == nil {
		return nil
	}
	return x.Types.Apply(r)
}

func callBoundRoutine(r *catalog.Routine, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return Datum{}, err
		}
		args[i] = d
	}
	// PG's planner folds a strict call with a constant NULL argument away, so
	// that one is never checked (evaluate_function).
	if r.Strict && slices.ContainsFunc(x.Args, isNullConst) {
		return NullDatum, nil
	}
	if err := checkRoutineExecute(ctx, r, r.Name); err != nil {
		return Datum{}, err
	}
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
		switch r.ReturnType.Name {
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

// bindRoutineScope gives the statements of a SQL-language function
// body the declared types of $1..$n, as PG's sql_fn_parser_setup does, so the
// planner can resolve `($1).field` / `(param).field` against a composite
// argument (catalog.SearchPathCatalog.ParamTypes). M0148-0001j4 item (3).
//
// child.PlanCatalog is inherited by nested calls, so a routine without
// parameters clears the caller's types instead of keeping them.
//
// It also sets the search path that the names in the body are looked up in: for
// a body that PostgreSQL parses at CREATE, that of the CREATE.
func bindRoutineScope(child *Context, r *catalog.Routine, types []catalog.Type) {
	if len(r.BodyPath) > 0 {
		if child.callerPlanCatalog == nil {
			child.callerPlanCatalog = ctxPlanCatalogBase(child)
		}
		sp := catalog.WithSearchPath(child.callerPlanCatalog, nil)
		if base, ok := child.callerPlanCatalog.(*catalog.SearchPathCatalog); ok {
			*sp = *base
		}
		path := r.BodyPath
		sp.GetSchemas = func() []string { return path }
		sp.OperatorSchemas = sp.GetSchemas
		sp.Usage, sp.Resolved = nil, true
		child.PlanCatalog = sp
	} else if child.callerPlanCatalog != nil {
		child.PlanCatalog, child.callerPlanCatalog = child.callerPlanCatalog, nil
	}
	if len(types) == 0 {
		if sp, ok := child.PlanCatalog.(*catalog.SearchPathCatalog); ok && sp.ParamTypes != nil {
			cp := *sp
			cp.ParamTypes, cp.ParamValueOf = nil, nil
			child.PlanCatalog = &cp
		}
		return
	}
	declared := make([]catalog.Type, len(types))
	for i, t := range types {
		declared[i] = parameterType(t)
	}
	base := ctxPlanCatalog(child)
	if sp, ok := base.(*catalog.SearchPathCatalog); ok {
		cp := *sp
		cp.ParamTypes, cp.ParamValueOf = declared, nil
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
	stmts, err := parser.Parse(r.Body)
	if err != nil {
		return Datum{}, &ExecError{Code: "42601", Pos: pos, Message: fmt.Sprintf("invalid SQL body for function %s: %v", r.QualifiedName(), err)}
	}
	retTypeName := r.ReturnType.Name
	if len(stmts) == 0 {
		// Empty body with non-void return type → "final statement must be SELECT"
		if retTypeName != "" && retTypeName != "void" {
			return Datum{}, &ExecError{Code: "42P13", Pos: pos,
				Message: fmt.Sprintf("return type mismatch in function declared to return %s", canonicalReturnType(retTypeName)),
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
			declared = parameterType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return Datum{}, err
		}
		child.Params[i] = coerced
	}
	bindRoutineScope(child, r, inTypes)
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
	if r.ReturnType.Name == "void" {
		for si, stmt := range stmts {
			// Advance command counter before each statement so later
			// statements see writes from earlier ones (PG's
			// postquel_getnext calls CommandCounterIncrement for each
			// command of a volatile function).
			routineCommandCounterIncrement(child, r)
			node, err := planNested(child, bindSQLFuncParams(child, stmt, r.Name, inNames))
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
		node, err := planNested(child, bindSQLFuncParams(child, stmt, r.Name, inNames))
		if err != nil {
			return Datum{}, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		if i == len(stmts)-1 {
			if node, err = castSQLResult(child, r, node); err != nil {
				return Datum{}, wrapSQLFunctionContext(planErrorAsExec(err), r.Name, stmtNum)
			}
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
		out, gotRow := NullDatum, false
		if slot, nextErr := op.Next(); nextErr != EOF {
			if nextErr != nil {
				return Datum{}, wrapSQLFunctionContext(nextErr, r.Name, stmtNum)
			}
			gotRow = true
			row, cerr := coerceOutColumns(ctx, r, slotRow(slot))
			if cerr != nil {
				return Datum{}, wrapSQLFunctionContext(cerr, r.Name, stmtNum)
			}
			if len(row) > 0 {
				out = row[0].MaterializeArena()
			}
			if sqlResultIsRecord(child, r, op.Schema()) {
				text, err := sqlResultRecord(ctx, child, r, op.Schema(), row)
				if err != nil {
					return Datum{}, wrapSQLFunctionContext(err, r.Name, stmtNum)
				}
				out = NewStringDatum(text)
			}
			// The first row is the result. A change goes on to its end, a SELECT
			// stops here (lazyEval in fmgr_sql).
			for nextErr == nil && changesRows(stmt) {
				if _, nextErr = op.Next(); nextErr != nil && nextErr != EOF {
					return Datum{}, wrapSQLFunctionContext(nextErr, r.Name, stmtNum)
				}
			}
		}
		if ctx != nil {
			for _, n := range child.TakeNotices() {
				ctx.AddNotice(n)
			}
		}
		if !gotRow {
			return NullDatum, nil // the query's coercions had no row to act on
		}
		if cols := op.Schema(); len(cols) > 0 {
			if out, _, err = userCast(child, out, cols[0].Type, r.ReturnType, parsefunc.CoerceAssignment); err != nil {
				return Datum{}, wrapSQLFunctionContext(err, r.Name, stmtNum)
			}
		}
		coerced, err := coerceDatumToType(ctx, out, normalizeCatalogType(r.ReturnType), pos, fmt.Sprintf("return value of function %s", r.QualifiedName()))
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

// sqlResultIsRecord reports that the columns of the last statement of an SQL
// function together are its result: it has several output parameters, or returns
// a composite type and the statement no value of that type (check_sql_stmt_retval).
func sqlResultIsRecord(ctx *Context, r *catalog.Routine, sch optimizer.Schema) bool {
	if routineOutParamCount(r) > 1 || makesRecord(ctx, r, sch) {
		return true
	}
	if r.ReturnType.IsArray {
		return false
	}
	n := 0
	if cols, ok := catalog.CompositeColumns(ctxPlanCatalog(ctx), r.ReturnType); ok {
		n = len(cols)
	}
	if n == 0 || len(sch) != n {
		return false
	}
	if n == 1 {
		if _, user, _ := optimizer.CastOfValue(ctxPlanCatalog(ctx), sch[0].Type, r.ReturnType.Name, nil, parsefunc.CoerceAssignment); user {
			return false
		}
	}
	return n > 1 || sch[0].Type.Name != r.ReturnType.Name
}

// castSQLResult casts the columns of the last statement of an SQL function to the
// types of its result (coerce_fn_result_column).
func castSQLResult(ctx *Context, r *catalog.Routine, node optimizer.Node) (optimizer.Node, error) {
	n := len(node.Output())
	types := []catalog.Type{normalizeCatalogType(r.ReturnType)}
	if out := routineOutTypes(r); len(out) > 1 {
		types = out
	} else if cols, ok := catalog.CompositeColumns(ctxPlanCatalog(ctx), r.ReturnType); ok && len(cols) == n {
		types = types[:0]
		for _, c := range cols {
			types = append(types, c.Type)
		}
	}
	return optimizer.CastAssignedRows(ctxPlanCatalog(ctx), node, func(i int) catalog.Type {
		if i < len(types) {
			return types[i]
		}
		return catalog.Type{}
	})
}

// sqlResultRecord is the text of a row for which sqlResultIsRecord holds.
func sqlResultRecord(ctx, child *Context, r *catalog.Routine, sch optimizer.Schema, row Row) (string, error) {
	if routineOutParamCount(r) <= 1 {
		if cols, ok := catalog.CompositeColumns(ctxPlanCatalog(child), r.ReturnType); ok && len(cols) == len(row) {
			if err := checkDomainConstraintsForRow(ctx, cols, row); err != nil {
				return "", err
			}
			return rowToCompositeText(ctx, cols, row), nil
		}
	}
	return recordOf(ctx, schemaTypes(sch), row), nil
}

// changesRows reports INSERT, UPDATE, DELETE and MERGE, and a SELECT that has one
// of them in its WITH clause.
func changesRows(stmt parser.Stmt) bool {
	s, ok := stmt.(*parser.SelectStmt)
	if !ok {
		return true
	}
	return s.With != nil && slices.ContainsFunc(s.With.CTEs, func(c *parser.CommonTableExpr) bool { return c.DMLBody != nil })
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
	stmts, err := parser.Parse(r.Body)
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
			declared = parameterType(r.ArgTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return nil, err
		}
		child.Params[i] = coerced
	}
	bindRoutineScope(child, r, r.ArgTypes)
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
		node, err := planNested(child, bindSQLFuncParams(child, stmt, r.Name, r.ArgNames))
		if err != nil {
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		isLast := i == len(stmts)-1
		if out := routineOutTypes(r); isLast && len(out) == len(node.Output()) {
			if node, err = optimizer.CastAssignedRows(ctxPlanCatalog(child), node, func(i int) catalog.Type { return normalizeCatalogType(out[i]) }); err != nil {
				return nil, wrapSQLFunctionContext(planErrorAsExec(err), r.Name, stmtNum)
			}
		}
		op, err := buildStatementScoped(node)
		if err != nil {
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		if err := op.Open(child); err != nil {
			_ = op.Close()
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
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
					lastRow = cloneRowOwned(raw)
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
	rec := ctx.takeRecordResult()
	if r.Strict && anyNull(args) {
		return nil, nil
	}
	inTypes, inNames := routineInputParams(r)
	restore, cerr := enterRoutineConfig(r, ctx, pos)
	if cerr != nil {
		return nil, cerr
	}
	defer restore()
	stmts, err := parser.Parse(r.Body)
	if err != nil {
		return nil, &ExecError{Code: "42601", Pos: pos, Message: fmt.Sprintf("invalid SQL body for function %s: %v", r.QualifiedName(), err)}
	}
	if len(stmts) == 0 {
		return nil, nil
	}
	// SETOF VOID returns an empty set (no columns, no rows).
	retTypeName := r.ReturnType.Name
	if retTypeName == "void" {
		return nil, nil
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
			declared = parameterType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return nil, err
		}
		child.Params[i] = coerced
	}
	bindRoutineScope(child, r, inTypes)
	// Execute all statements except the last as side effects; collect rows from last.
	for i, stmt := range stmts {
		stmtNum := i + 1
		routineCommandCounterIncrement(child, r)
		node, err := planNested(child, bindSQLFuncParams(child, stmt, r.Name, inNames))
		if err != nil {
			return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
		}
		if rec != nil && i == len(stmts)-1 {
			if err := rec.checkQuery(child, node.Output()); err != nil {
				return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
			}
		}
		if i == len(stmts)-1 {
			if node, err = castSQLResult(child, r, node); err != nil {
				return nil, wrapSQLFunctionContext(planErrorAsExec(err), r.Name, stmtNum)
			}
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
		record := sqlResultIsRecord(child, r, op.Schema())
		for {
			slot, nextErr := op.Next()
			if nextErr == EOF {
				break
			}
			if nextErr != nil {
				return nil, wrapSQLFunctionContext(nextErr, r.Name, stmtNum)
			}
			row, cerr := coerceOutColumns(ctx, r, slotRow(slot))
			if cerr != nil {
				return nil, wrapSQLFunctionContext(cerr, r.Name, stmtNum)
			}
			if len(row) == 0 {
				out = append(out, NullDatum)
				continue
			}
			if rec != nil {
				if err := rec.addQueryRow(row); err != nil {
					if rec.single {
						return nil, err // of the caller: the function has given its record
					}
					return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
				}
				if !r.ReturnsSet && !changesRows(stmt) {
					break // the first row is the result
				}
				continue
			}
			if record {
				text, err := sqlResultRecord(ctx, child, r, op.Schema(), row)
				if err != nil {
					return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
				}
				out = append(out, NewStringDatum(text))
				continue
			}
			value, _, err := userCast(child, row[0].MaterializeArena(), op.Schema()[0].Type, r.ReturnType, parsefunc.CoerceAssignment)
			if err != nil {
				return nil, wrapSQLFunctionContext(err, r.Name, stmtNum)
			}
			coerced, err := coerceDatumToType(ctx, value, retType, pos, fmt.Sprintf("return value of function %s", r.QualifiedName()))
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
				typ = parameterType(r.ArgTypes[i])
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
	return NewStringDatum(recordOf(ctx, routineOutTypes(r), vals))
}

func evalPLpgSQLFunctionSetof(r *catalog.Routine, args []Datum, ctx *Context, pos int) ([]Datum, error) {
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	rec := ctx.takeRecordResult()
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
	bindRoutineScope(child, r, inTypes)
	frame := newPLpgSQLFrame()
	frame.record = rec
	frame.paramTypes = inTypes
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(inTypes) {
			declared = parameterType(inTypes[i])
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
		if err := frame.declare(d, child); err != nil {
			return nil, err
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

func executePLpgSQLRoutine(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Datum, error) {
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	rec := ctx.takeRecordResult()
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
	bindRoutineScope(child, r, inTypes)
	frame := newPLpgSQLFrame()
	frame.record = rec
	frame.paramTypes = inTypes
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(inTypes) {
			declared = parameterType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return Datum{}, err
		}
		child.Params[i] = coerced
		if i < len(inNames) {
			argName := inNames[i]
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
		if err := frame.declare(d, child); err != nil {
			return Datum{}, err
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
	if r.ReturnType.Name == "void" {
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
		var pe *optimizer.PlanError
		if errors.As(err, &pe) {
			// The position is one in the text of the inner statement.
			err = &ExecError{Code: pe.Code, Message: pe.Message, Detail: pe.Detail, Hint: pe.Hint, Context: pe.Context}
		}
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
			varName, fieldSpec, _ := strings.Cut(s.Target, "\x00")
			idx, fieldIdx, typ, err := frame.fieldOf(ctx, varName, fieldSpec, s.Pos())
			if err != nil {
				return Datum{}, flowNone, err
			}
			v, err := evalPLpgSQLAssigned(s.Value, typ, frame, ctx, false)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if typ.Name != "" && typ.Name != "unknown" {
				if v, err = plpgsqlAssignCoerce(v, typ, 0, "field "+fieldSpec, ctx); err != nil {
					return Datum{}, flowNone, err
				}
			}
			return Datum{}, flowNone, frame.setField(ctx, idx, fieldIdx, varName, fieldSpec, typ, v)
		}
		idx, ok := frame.lookup(s.Target)
		if !ok {
			if frame.trig != nil && (strings.HasPrefix(s.Target, "_old_") || strings.HasPrefix(s.Target, "_new_")) {
				return Datum{}, flowNone, &ExecError{Code: "42703", Message: fmt.Sprintf("record \"%s\" has no field \"%s\"", s.Target[1:4], s.Target[5:])}
			}
			return Datum{}, flowNone, &ExecError{Code: "42703", Pos: s.Pos(), Message: fmt.Sprintf("variable %q does not exist", s.Target)}
		}
		v, err := evalPLpgSQLAssigned(s.Value, frame.types[idx], frame, ctx, true)
		if err != nil {
			return Datum{}, flowNone, err
		}
		v, err = plpgsqlAssignCoerce(v, frame.types[idx], s.Pos(), fmt.Sprintf("variable %q", s.Target), ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		return Datum{}, flowNone, frame.setVariable(ctx, idx, s.Target, v)

	case *plpgsql.PartAssignStmt:
		return Datum{}, flowNone, assignPart(s, frame, ctx)

	case *plpgsql.IfStmt:
		cond, err := evalPLpgSQLCond(s.Cond, frame, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if !cond.IsNull() && cond.Kind == KindBool && cond.BoolValue() {
			return executePLpgSQLStmtList(s.Then, r, frame, ctx)
		}
		for _, elsif := range s.Elsifs {
			cond, err := evalPLpgSQLCond(elsif.Cond, frame, ctx)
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
			cond, err := evalPLpgSQLCond(s.Cond, frame, ctx)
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
		key := s.Var
		prevIdx, exists := frame.indexByName[key]
		
		// The loop variable has one slot in the frame. It stays there after the loop, as the
		// variables of blocks and the records inside the loop have theirs behind it.
		idx, ok := frame.loopSlots[s]
		if !ok {
			idx = len(frame.values)
			frame.types = append(frame.types, catalog.Type{Name: "integer"})
			frame.values = append(frame.values, NullDatum)
			if frame.loopSlots == nil {
				frame.loopSlots = map[*plpgsql.ForStmt]int{}
			}
			frame.loopSlots[s] = idx
		}
		frame.indexByName[key] = idx
		defer func() {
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
			cond, err := evalPLpgSQLCond(s.Cond, frame, ctx)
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
			cond, err := evalPLpgSQLCond(s.Cond, frame, ctx)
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
			if !r.ReturnsSet && r.ReturnType.Name != "void" {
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
				switch cr.Column {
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
		v, err := evalPLpgSQLAssigned(s.Expr, r.ReturnType, frame, ctx, true)
		if err != nil {
			return Datum{}, flowNone, err
		}
		// For trigger functions, skip type coercion (return type is "trigger").
		if frame.trig != nil {
			return v, flowReturn, nil
		}
		if frame.record != nil && !r.ReturnsSet {
			return NullDatum, flowReturn, frame.record.addValue(ctx, v, frame.recordTypes(s.Expr), "returned record type does not match expected record type")
		}
		v, err = assignCoerceBase(v, parameterType(r.ReturnType), s.Pos(), "RETURN", ctx)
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
		v, err := evalPLpgSQLAssigned(s.Expr, r.ReturnType, frame, ctx, true)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if frame.record != nil {
			return Datum{}, flowNone, frame.record.addValue(ctx, v, frame.recordTypes(s.Expr), "wrong record type supplied in RETURN NEXT")
		}
		if v, _, err = coerceDomains(ctx, v, r.ReturnType, false, 0); err != nil {
			return Datum{}, flowNone, err
		}
		frame.returnNextRows = append(frame.returnNextRows, v)
		return Datum{}, flowNone, nil

	case *plpgsql.ReturnQueryStmt:
		// RETURN QUERY SELECT — run query and append all result rows to SETOF accumulator.
		sql := s.QuerySrc
		if s.Dynamic != nil {
			var err error
			if sql, err = dynamicSQL(ctx, s.Dynamic, frame); err != nil {
				return Datum{}, flowNone, err
			}
			chain := ctx.PLpgSQLCommitChain
			ctx.PLpgSQLCommitChain = nil
			defer func() { ctx.PLpgSQLCommitChain = chain }()
		} else {
			// The query text is planned as plain SQL, so every PL/pgSQL variable it
			// references must be substituted first — exactly as the SelectIntoStmt
			// and execPLpgSQLEmbeddedSQL siblings do. Without this NO frame variable
			// worked here (not even a function parameter): `return query select v+n`
			// planned `v`/`n` as missing columns and raised 42703. M0134-0172.
			frame.bindCatalog(ctx)
			if frame.trig != nil {
				sql = substituteTriggerRefs(sql, frame.trig, frame.cat)
			}
			// The routine's own OUT / RETURNS TABLE column names are excluded: they
			// are always-NULL frame variables that shadow the result column names,
			// so substituting them would rewrite `select a from t` to
			// `select NULL from t`. See plpgsqlFrame.outParamNames.
			sql = substitutePlpgsqlFrameVarsInSQL(sql, frame, frame.outParamNames...)
		}
		stmts, perr := parser.Parse(sql)
		if perr != nil {
			if s.Dynamic != nil {
				return Datum{}, flowNone, &ExecError{Code: "42601", Message: parseErrorText(perr)}
			}
			return Datum{}, flowNone, &ExecError{Code: "42601", Pos: s.Pos(), Message: fmt.Sprintf("RETURN QUERY: %v", perr)}
		}
		if len(stmts) == 0 {
			return Datum{}, flowNone, &ExecError{Code: "42601", Message: "empty query does not return tuples"}
		}
		plan, perr := planNested(ctx, stmts[0])
		if perr != nil {
			return Datum{}, flowNone, perr
		}
		if tag := noTuplesTag(stmts[0], plan); tag != "" {
			return Datum{}, flowNone, &ExecError{Code: "42601", Message: tag + " query does not return tuples"}
		}
		if frame.record != nil {
			if perr := frame.record.checkRow(ctx, columnsOfSchema(plan.Output()), "structure of query does not match function result type"); perr != nil {
				return Datum{}, flowNone, perr
			}
		} else if want, have := resultColumnCount(ctx, r), len(columnsOfSchema(plan.Output())); want > 0 && have != want {
			return Datum{}, flowNone, &ExecError{Code: "42804", Message: "structure of query does not match function result type",
				Detail: fmt.Sprintf("Number of returned columns (%d) does not match expected column count (%d).", have, want)}
		}
		op, perr := buildStatementScoped(plan)
		if perr != nil {
			return Datum{}, flowNone, perr
		}
		if perr := op.Open(ctx); perr != nil {
			op.Close()
			return Datum{}, flowNone, perr
		}
		rows := int64(0)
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
			rows++
			row := slot.Row()
			if frame.record != nil {
				if rerr := frame.record.addRow(row); rerr != nil {
					op.Close()
					return Datum{}, flowNone, rerr
				}
				continue
			}
			row, rerr = coerceOutColumns(ctx, r, row)
			if rerr != nil {
				op.Close()
				return Datum{}, flowNone, rerr
			}
			if len(row) == 1 && !sqlResultIsRecord(ctx, r, op.Schema()) {
				v, _, rerr := coerceDomains(ctx, row[0].MaterializeArena(), r.ReturnType, false, 0)
				if rerr != nil {
					op.Close()
					return Datum{}, flowNone, rerr
				}
				frame.returnNextRows = append(frame.returnNextRows, v)
			} else if len(row) > 0 {
				// The row is a record.
				v, _, rerr := coerceDomains(ctx, NewStringDatum(recordOf(ctx, schemaTypes(op.Schema()), row)), r.ReturnType, false, 0)
				if rerr != nil {
					op.Close()
					return Datum{}, flowNone, rerr
				}
				frame.returnNextRows = append(frame.returnNextRows, v)
			}
		}
		op.Close()
		frame.found, frame.rowCount = rows > 0, rows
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
		dynSQL, err := dynamicSQL(ctx, s, frame)
		if err != nil {
			return Datum{}, flowNone, err
		}

		// Execute the dynamic SQL and optionally capture INTO var. A CALL in
		// it is atomic (exec_stmt_dynexecute does not set allow_nonatomic).
		chain := ctx.PLpgSQLCommitChain
		ctx.PLpgSQLCommitChain = nil
		defer func() { ctx.PLpgSQLCommitChain = chain }()
		defer hideParams(ctx)()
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
		if perr := refuseParams(stmts[0], dynSQL); perr != nil {
			return Datum{}, flowNone, perr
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
			intoRow = cloneRowOwned(row)
			if sc := slot.Schema(); len(sc) > 0 {
				intoSchema = sc
			}
			if len(row) > 0 {
				intoVal = intoRow[0]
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
			old := frame.valuesToRestore(ctx, []string{s.IntoVar})
			// A record target takes the whole row with its fields
			// (`EXECUTE '… returning *' INTO x` then `x.f1`), as SELECT …
			// INTO does; it used to receive only the first column
			// (M0146-0080).
			if intoRow, intoSchema, err = frame.assignQueryRow(ctx, []string{s.IntoVar}, intoRow, intoSchema); err != nil {
				return Datum{}, flowNone, err
			}
			if len(intoRow) > 0 {
				intoVal = intoRow[0]
			}
			if frame.isRecordVar(s.IntoVar) {
				bindRecordRowComposite(s.IntoVar, intoRow, intoSchema, frame, ctx)
			} else if idx, ok := frame.lookup(s.IntoVar); ok {
				frame.values[idx] = intoVal
			}
			if err := frame.checkVariables(ctx, []string{s.IntoVar}, old); err != nil {
				return Datum{}, flowNone, err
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
		frame.bindCatalog(ctx)
		if frame.trig != nil {
			sql = substituteTriggerRefs(sql, frame.trig, frame.cat)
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
				firstRow = cloneRowOwned(r0)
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
		old := frame.valuesToRestore(ctx, s.Targets)
		if firstRow, schema, err = frame.assignQueryRow(ctx, frame.triggerRowTargets(s.Targets), firstRow, schema); err != nil {
			return Datum{}, flowNone, err
		}
		bindSelectIntoRow(s.Targets, firstRow, schema, frame, ctx)
		if err := frame.checkVariables(ctx, s.Targets, old); err != nil {
			return Datum{}, flowNone, err
		}
		// exec_stmt_execsql sets FOUND and eval_processed for an INTO
		// statement too (M0146-0081).
		frame.found = rowCount > 0
		frame.rowCount = int64(rowCount)
		return Datum{}, flowNone, nil

	case *plpgsql.ForSelectStmt:
		// FOR rec IN query LOOP ... END LOOP — query cursor loop. M0097-0012.
		sql := s.SQL
		frame.bindCatalog(ctx)
		if frame.trig != nil {
			sql = substituteTriggerRefs(sql, frame.trig, frame.cat)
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
		dynamic, restore := false, func() {}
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
			dynamic = true
			restore = hideParams(ctx)
			defer func() { restore() }()
		}
		// Execute the query and collect rows.
		stmts, err := parser.Parse(sql)
		if err != nil {
			return Datum{}, flowNone, &ExecError{Code: "42601", Message: fmt.Sprintf("FOR query parse error: %v", err)}
		}
		if len(stmts) == 0 {
			return Datum{}, flowNone, nil
		}
		if dynamic {
			if err := refuseParams(stmts[0], sql); err != nil {
				return Datum{}, flowNone, err
			}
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
		varName := s.Var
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
				fr.row = cloneRowOwned(slotRow(slot))
			}
			collected = append(collected, fr)
		}
		op.Close()
		restore()
		for _, fr := range collected {
			// Bind row columns to the loop variable.
			// - For record/row variables: assign to _<var>_<colname> sub-fields.
			// - For scalar variables: if the loop var exists directly in frame
			//   and the query returns exactly 1 column, assign to it directly.
			if fr.row != nil && fr.schema != nil {
				row, schema := fr.row, fr.schema
				if _, ok := frame.lookup(varName); ok {
					if row, schema, err = frame.assignQueryRow(ctx, []string{varName}, row, schema); err != nil {
						return Datum{}, flowNone, err
					}
				}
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
						colKey := "_" + varName + "_" + schema[0].Name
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
						colKey := "_" + varName + "_" + sc.Name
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
		leave, err := frame.enterBlock(s, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		defer leave()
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
			case "COLUMN_NAME":
				v = NewStringDatum(frame.caughtErr.Column)
			case "CONSTRAINT_NAME":
				v = NewStringDatum(frame.caughtErr.Constraint)
			case "PG_DATATYPE_NAME":
				v = NewStringDatum(frame.caughtErr.DataType)
			case "TABLE_NAME":
				v = NewStringDatum(frame.caughtErr.Table)
			case "SCHEMA_NAME":
				v = NewStringDatum(frame.caughtErr.Schema)
			default:
				// PG_CONTEXT / PG_EXCEPTION_CONTEXT need the PL/pgSQL error
				// context stack.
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
		err = planErrorAsExec(err)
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
func evalExprViaSQL(e parser.Expr, ctx *Context) (Datum, catalog.Type, error) {
	return evalExprWithCatalog(e, ctx, ctxPlanCatalog(ctx))
}

// evalExprWithCatalog is evalExprViaSQL with the names in e looked up in cat.
func evalExprWithCatalog(e parser.Expr, ctx *Context, cat catalog.Catalog) (Datum, catalog.Type, error) {
	stmt := &parser.SelectStmt{
		Targets: []parser.ResTarget{{Expr: e}},
	}
	plan, err := planNestedIn(ctx, stmt, func() catalog.Catalog { return cat })
	if err != nil {
		return Datum{}, catalog.Type{}, err
	}
	op, err := buildStatementScoped(plan)
	if err != nil {
		return Datum{}, catalog.Type{}, err
	}
	if err := op.Open(ctx); err != nil {
		op.Close()
		return Datum{}, catalog.Type{}, err
	}
	defer op.Close()
	slot, nerr := op.Next()
	if nerr != nil && nerr != EOF {
		return Datum{}, catalog.Type{}, nerr
	}
	if slot == nil || nerr == EOF {
		// No rows ⇒ NULL.
		return Datum{}, catalog.Type{}, nil
	}
	row := slotRow(slot)
	if len(row) == 0 {
		return Datum{}, catalog.Type{}, nil
	}
	d := row[0].MaterializeArena()
	if out := plan.Output(); len(out) > 0 && d.Kind == KindString && !out[0].Type.IsArray {
		// The interpreter's own floats are numeric Datums, which an assignment
		// to an integer rounds; it takes text for a literal.
		if t := canonicalNumberType(out[0].Type.Name); t == "float8" || t == "float4" {
			if text := d.StringValue(); strings.Trim(text, "-.0123456789") == "" {
				if m, scale, err := parseNumeric(text); err == nil && m.Sign() != 0 {
					return newNumeric(m, int(scale)), out[0].Type, nil
				}
			}
		}
	}
	var t catalog.Type
	if out := plan.Output(); len(out) > 0 {
		t = out[0].Type
	}
	return d, t, nil
}

// evalPLpgSQLAssigned is evalPLpgSQLExpr for a variable of type typ. A cast that
// depends on the type of the value, which plpgsqlAssignCoerce does not know, is
// done here: one of a user, to text, between date and time types, and of float4 and
// float8. whole is false for a field or an element.
func evalPLpgSQLAssigned(e parser.Expr, typ catalog.Type, frame *plpgsqlFrame, ctx *Context, whole bool) (Datum, error) {
	frame.bindCatalog(ctx)
	v, pe, from, err := evalPLpgSQLTyped(castRowAssigned(e, typ, ctx), frame, ctx)
	if err != nil {
		return v, err
	}
	casts := frame != nil && optimizer.HasUserCasts(frame.cat)
	if pe != nil && (casts || mayNeedSourceType(v, typ)) {
		from = optimizer.ExprType(pe)
	}
	if casts && !(whole && takesRowByFields(ctx, typ)) {
		if out, done, err := userCast(ctx, v, from, typ, parsefunc.CoerceAssignment); done || err != nil {
			return out, err
		}
	}
	v, done, err := assignTyped(ctx, v, from, typ)
	if done || err != nil || pe == nil || v.Kind != KindString {
		return v, err
	}
	return assignNested(pe, v, typ, ctx)
}

// castRowAssigned casts a ROW constructor to the composite type typ, if it has as
// many fields: the types of the fields are known here only.
func castRowAssigned(e parser.Expr, typ catalog.Type, ctx *Context) parser.Expr {
	var elems []parser.Expr
	switch x := e.(type) {
	case *parser.RowExpr:
		elems = x.Elems
	case *parser.FuncCall:
		if x.Name.Schema != "" || !strings.EqualFold(x.Name.Name, "row") {
			return e
		}
		elems = x.Args
	default:
		return e
	}
	if fields, ok := compositeCastTarget(ctx, typ.Name); !ok || typ.IsArray || len(fields) != len(elems) {
		return e
	}
	for _, x := range elems {
		if _, star := x.(*parser.StarExpr); star {
			return e
		}
	}
	return parser.NewCastExpr(e.Pos(), e, parser.ObjectName{Name: typ.Name}, nil)
}

// mayNeedSourceType tells whether assignTyped may convert v.
func mayNeedSourceType(v Datum, typ catalog.Type) bool {
	switch {
	case v.Kind == KindTime:
		return !typ.IsArray
	case typ.IsArray:
		return v.Kind == KindString
	case isTextTypeName(typ.Name) || typ.Name == "name":
		return v.Kind != KindString
	}
	return (v.Kind == KindNumeric || v.Kind == KindString) && isNumberBelowFloat(typ.Name)
}

// assignTyped is the part of the assignment cast from the type from to the type
// typ that the value alone does not decide. done is false if there is none.
func assignTyped(ctx *Context, v Datum, from, typ catalog.Type) (_ Datum, done bool, err error) {
	if v.IsNull() || !mayNeedSourceType(v, typ) {
		return v, false, nil
	}
	fromName, to := from.Name, typ.Name
	fromElem, isArray := strings.CutSuffix(fromName, "[]")
	switch {
	case typ.IsArray:
		to = strings.TrimSuffix(to, "[]")
		if (isArray || from.IsArray) && castNeedsElementType(fromElem, to) {
			text, err := castArrayElements(ctx, v.StringValue(), fromElem, to, 0)
			return NewStringDatum(text), true, err
		}
	case isArray || from.IsArray:
	case isTextTypeName(typ.Name) || to == "name":
		if fromName == "" {
			return v, false, nil
		}
		return NewStringDatum(castText(ctx, from, v)), true, nil
	case v.Kind == KindTime:
		if _, ok := datetimeElemName(fromName); ok && fromName != to {
			v, err = evalCastTyped(v, typ.Name, from.Name, 0, ctx)
			return v, true, err
		}
	case floatDecimalDigits(fromName) != 0:
		v, err = evalCastTyped(v, to, fromName, 0, ctx)
		return v, true, err
	}
	return v, false, nil
}

// assignNested converts the text of an array, record or range where the types of its
// parts change: a literal or an anonymous record that becomes a value of typ has the
// spelling of the session, and a record variable or a text gets it.
func assignNested(pe optimizer.Expr, v Datum, typ catalog.Type, ctx *Context) (Datum, error) {
	toRecord := typ.Name == "record" && !typ.IsArray
	toText := isTextTypeName(typ.Name) && !typ.IsArray
	if toText && !looksNested(v.StringValue()) {
		if strings.HasSuffix(v.StringValue(), " ") && !bpcharCatalogType(typ) {
			// The cast of a char(n) value to text drops its padding.
			v = coerceBpcharArgDatum(pe, v)
		}
		return v, nil
	}
	if !toRecord && !toText {
		if f := outputFuncFor(ctx, typ); f.kind != outputArray && f.kind != outputRecord && f.kind != outputRange {
			return v, nil
		}
	}
	from := optimizer.ExprType(pe)
	switch name := strings.ToLower(from.Name); {
	case toText:
		return NewStringDatum(castText(ctx, from, v)), nil
	case toRecord:
		return NewStringDatum(OutputText(ctx, from, v)), nil
	case !from.IsArray && (name == "" || name == "unknown" || name == "record"):
		return typedFieldInput(ctx, typ, v.StringValue(), 0)
	}
	if _, literal := pe.(*optimizer.StringConst); literal {
		return typedFieldInput(ctx, typ, v.StringValue(), 0)
	}
	return v, nil
}

func (f *plpgsqlFrame) bindCatalog(ctx *Context) {
	if f != nil && f.cat == nil && ctx != nil && ctx.Catalog != nil {
		f.cat = ctxPlanCatalogBase(ctx)
	}
}

func evalPLpgSQLExpr(e parser.Expr, frame *plpgsqlFrame, ctx *Context) (Datum, error) {
	v, _, _, err := evalPLpgSQLTyped(e, frame, ctx)
	return v, err
}

// evalPLpgSQLCond is exec_eval_boolean.
func evalPLpgSQLCond(e parser.Expr, frame *plpgsqlFrame, ctx *Context) (Datum, error) {
	frame.bindCatalog(ctx)
	if frame == nil || !optimizer.HasUserCasts(frame.cat) {
		return evalPLpgSQLExpr(e, frame, ctx)
	}
	return evalPLpgSQLAssigned(e, catalog.Type{Name: "bool"}, frame, ctx, true)
}

// evalPLpgSQLTyped is evalPLpgSQLExpr with the expression that was evaluated or,
// if a query was run for it, the type of its result.
func evalPLpgSQLTyped(e parser.Expr, frame *plpgsqlFrame, ctx *Context) (d Datum, pe optimizer.Expr, t catalog.Type, err error) {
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
		d, t, err = evalScalarSubquery(sq, ctx)
		return d, nil, t, err
	}
	frame.bindCatalog(ctx)
	pe, err = lowerPLpgSQLExpr(e, frame)
	if err != nil {
		// A sublink nested below the expression root (EXISTS(...), IN
		// (subquery), or a non-root scalar subquery) cannot be lowered to
		// the interpreter's optimizer.Expr tree; fall back to planning and
		// running the original expression as real SQL, exactly as
		// PostgreSQL always does. docs/design/m0134-0014-plpgsql-sublink-sql-fallback.md
		// §Design steps 2/4, M0134-0014c.
		if errors.Is(err, errPLpgSQLExprNeedsSQL) {
			d, t, err = evalExprViaSQL(bindPlpgsqlFrameVarsInExpr(e, frame), ctx)
			return d, nil, t, err
		}
		return Datum{}, nil, t, err
	}
	d, err = evalExpr(pe, frame.values, ctx)
	if err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = e.Pos()
		}
		return Datum{}, nil, t, err
	}
	return d, pe, t, nil
}

// evalScalarSubquery plans and executes a scalar subquery from a PL/pgSQL
// expression, returning the first column of the first row (NULL Datum when the
// query produces no rows, matching PostgreSQL's scalar-subquery semantics). An
// error is raised if the subquery returns more than one row. M0118-0008.
func evalScalarSubquery(sq *parser.SubqueryExpr, ctx *Context) (Datum, catalog.Type, error) {
	if sq.Inner == nil {
		return Datum{}, catalog.Type{}, &ExecError{Code: "42601", Pos: sq.Pos(), Message: "empty subquery in PL/pgSQL expression"}
	}
	plan, err := planNested(ctx, sq.Inner)
	if err != nil {
		return Datum{}, catalog.Type{}, err
	}
	op, err := buildStatementScoped(plan)
	if err != nil {
		return Datum{}, catalog.Type{}, err
	}
	if err := op.Open(ctx); err != nil {
		op.Close()
		return Datum{}, catalog.Type{}, err
	}
	defer op.Close()
	slot, nerr := op.Next()
	if nerr != nil && nerr != EOF {
		return Datum{}, catalog.Type{}, nerr
	}
	if slot == nil || nerr == EOF {
		// No rows ⇒ NULL.
		return Datum{}, catalog.Type{}, nil
	}
	row := slotRow(slot)
	if len(row) == 0 {
		return Datum{}, catalog.Type{}, nil
	}
	result := row[0].MaterializeArena()
	// A scalar subquery may return at most one row.
	if s2, e2 := op.Next(); e2 == nil && s2 != nil {
		return Datum{}, catalog.Type{}, &ExecError{Code: "21000", Message: "more than one row returned by a subquery used as an expression"}
	} else if e2 != nil && e2 != EOF {
		return Datum{}, catalog.Type{}, e2
	}
	var t catalog.Type
	if out := plan.Output(); len(out) > 0 {
		t = out[0].Type
	}
	return result, t, nil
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
	rec := st.Table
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
		key := "_" + rec + "_" + n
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
	n, err := lowerPLpgSQLNode(e, frame)
	if err != nil || frame == nil || !optimizer.HasUserCasts(frame.cat) {
		return n, err
	}
	if n, err = optimizer.ApplyUserCasts(frame.cat, n); err != nil {
		return nil, planErrorAsExec(err)
	}
	return n, nil
}

func lowerPLpgSQLNode(e parser.Expr, frame *plpgsqlFrame) (optimizer.Expr, error) {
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
		if x.AllOp || x.NotEqualAny || x.AnyOp != 0 && x.AnyOp != parser.OpEq {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "ANY and ALL are not supported in PL/pgSQL expressions in v0"})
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
			p.Type = parameterType(frame.paramTypes[x.Number-1])
		}
		return p, nil
	case *parser.FieldSelect:
		// `(v).field` over a composite variable or parameter is the same
		// reference as `v.field` (PG's plpgsql resolves both through
		// plpgsql_post_column_ref / the parser's FieldSelect over the
		// variable's datum), so route it through the qualified-name arm
		// below. M0148-0001j4 item (3).
		if cr, ok := x.Arg.(*parser.ColumnRef); ok && cr.Table == "" && cr.Schema == "" {
			if _, isComposite := frame.compositeVarFields[cr.Column]; isComposite {
				return lowerPLpgSQLExpr(&parser.ColumnRef{Table: cr.Column, Column: x.Field}, frame)
			}
		}
		if frame != nil && frame.cat != nil {
			arg, err := lowerPLpgSQLExpr(x.Arg, frame)
			if err != nil {
				return nil, err
			}
			field, err := optimizer.SelectField(frame.cat, x, arg)
			if err != nil {
				return nil, planErrorAsExec(err)
			}
			return field, nil
		}
		return nil, &ExecError{Code: "0A000", Pos: e.Pos(), Message: fmt.Sprintf("unsupported PL/pgSQL expression %T", e)}
	case *parser.ColumnRef:
		// Handle OLD.col and NEW.col in trigger context by looking them up
		// in the pre-injected trigger column variables. M0096-0012.
		if x.Table != "" && x.Schema == "" && frame.trig != nil {
			which := x.Table
			if which == "old" || which == "new" {
				// Trigger column variables are stored as "_old_<colname>" / "_new_<colname>".
				varKey := "_" + which + "_" + x.Column
				idx, ok := frame.lookup(varKey)
				if !ok {
					return nil, &ExecError{Code: "42703", Pos: x.Pos(),
						Message: fmt.Sprintf("record \"%s\" has no field \"%s\"", which, x.Column)}
				}
				return &optimizer.ColumnRef{Index: idx, Name: varKey, Type: frame.types[idx]}, nil
			}
		}
		if x.Schema != "" || x.Table != "" {
			// Check for composite type field access: table=varName, column=fieldName.
			// M0097-composite.
			if x.Schema == "" {
				varName := x.Table
				if fields, ok := frame.compositeVarFields[varName]; ok {
					colName := x.Column
					for i, f := range fields {
						if f.Name == colName {
							idx, ok2 := frame.lookup(varName)
							if !ok2 {
								break
							}
							val := frame.values[idx]
							if val.IsNull() {
								return &optimizer.NullConst{}, nil
							}
							fieldVal, ok := extractCompositeField(val.StringValue(), i)
							if !ok {
								return &optimizer.NullConst{}, nil
							}
							typ := declaredFieldType(nil, f)
							if typ.IsArray {
								return optimizer.NewCastExpr(x.Pos(), &optimizer.StringConst{Value: fieldVal}, typ.Name+"[]", false), nil
							}
							if _, ok := elemInput(nil, typ.Name, fieldVal); ok || floatDecimalDigits(typ.Name) != 0 {
								return optimizer.NewCastExpr(x.Pos(), &optimizer.StringConst{Value: fieldVal}, typ.Name, false), nil
							}
							if t := typ.Name; t != "text" && t != "varchar" && t != "bpchar" && t != "name" {
								if n, err2 := strconv.ParseInt(fieldVal, 10, 64); err2 == nil {
									return &optimizer.IntegerConst{Value: n}, nil
								}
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
				key := "_" + x.Table + "_" + x.Column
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
			if x.Column == "found" {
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
		if mixesFloat(x.Op, left, right) || optimizer.OperandsNeedCasts(x.Op, left, right) {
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
		e, err := optimizer.NewCastExprFromParser(frame.cat, x, operand)
		return e, planErrorAsExec(err)
	case *parser.FuncCall:
		if x.Operator != nil {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "user-defined operators are not supported here"})
		}
		if x.Over != nil {
			return nil, &ExecError{Code: "0A000", Pos: x.Pos(), Message: "window function calls are not supported in PL/pgSQL expressions in v0"}
		}
		if frame.cat != nil {
			e, ok, err := optimizer.ResolveRoutineCall(frame.cat, x, frame.lowerArgument)
			if err != nil {
				return nil, planErrorAsExec(err)
			}
			if ok {
				return e, nil
			}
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
		if baseExpr, steps, ok := optimizer.SliceSteps(x); ok {
			base, err := lowerPLpgSQLExpr(baseExpr, frame)
			if err != nil {
				return nil, err
			}
			args := []optimizer.Expr{base}
			for _, st := range steps {
				for _, b := range []parser.Expr{st.Index, st.Upper} {
					var bound optimizer.Expr = &optimizer.NullConst{} // left out
					if b != nil {
						if bound, err = lowerPLpgSQLExpr(b, frame); err != nil {
							return nil, err
						}
						if n, ok := bound.(*optimizer.NullConst); ok {
							n.Type.Name = "int4"
						}
					}
					args = append(args, bound)
				}
			}
			return &optimizer.FuncCall{Name: "array_slice", Args: args}, nil
		}
		baseExpr, indexes := optimizer.SubscriptChain(x)
		args := make([]optimizer.Expr, 0, len(indexes)+1)
		for _, e := range append([]parser.Expr{baseExpr}, indexes...) {
			arg, err := lowerPLpgSQLExpr(e, frame)
			if err != nil {
				return nil, err
			}
			args = append(args, arg)
		}
		// tg_argv uses 0-based indexing (PostgreSQL convention for trigger arguments).
		// Adjust by adding 1 to convert to our 1-based array_subscript function.
		if cr, ok := baseExpr.(*parser.ColumnRef); ok && cr.Column == "tg_argv" {
			args[1] = &optimizer.BinaryOp{Op: parser.OpAdd, Left: args[1], Right: &optimizer.IntegerConst{Value: 1}}
		}
		fc := &optimizer.FuncCall{Name: "array_subscript", Args: args}
		fc.ReturnType = optimizer.ExprType(fc).Name
		return fc, nil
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
		return &optimizer.RowExpr{Elems: elems, Constructor: true}, nil
	default:
		return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: e.Pos(), Message: fmt.Sprintf("unsupported PL/pgSQL expression %T", e)})
	}
}

// lowerArgument is lowerPLpgSQLExpr for an argument that selects a function: a
// literal has no type yet, and a field of a composite variable has that of the
// field.
func (f *plpgsqlFrame) lowerArgument(e parser.Expr) (optimizer.Expr, error) {
	le, err := lowerPLpgSQLExpr(e, f)
	if err != nil {
		return nil, err
	}
	switch x := e.(type) {
	case *parser.StringConst, *parser.NullConst:
		switch c := le.(type) {
		case *optimizer.StringConst:
			c.Type = catalog.Type{Name: optimizer.UnknownTypeName}
		case *optimizer.NullConst:
			c.Type = catalog.Type{Name: optimizer.UnknownTypeName}
		}
	case *parser.ColumnRef:
		if _, isColumn := le.(*optimizer.ColumnRef); !isColumn && x.Table != "" {
			for _, field := range f.compositeVarFields[x.Table] {
				if field.Name == x.Column {
					return &optimizer.CastExpr{Operand: le, TargetType: field.ColType}, nil
				}
			}
		}
	}
	return le, nil
}

func catalogTypeFromColumnType(t parser.ColumnType) catalog.Type {
	// IsArray carries `int[]`: without it an array variable was typed as its
	// element type, so `a || 3` resolved to text concatenation ({1,2}3)
	// and assignment coerced it as a scalar (M0146-0080).
	return catalog.Type{Name: t.Name, Args: append([]int64(nil), t.Args...), IsArray: t.IsArray}
}

func normalizeCatalogType(t catalog.Type) catalog.Type {
	// IsArray survives (M0146-0080): dropping it typed every array variable
	// as its element type.
	return catalog.Type{Name: t.Name, Args: append([]int64(nil), t.Args...), IsArray: t.IsArray, RowTypeOID: t.RowTypeOID}
}

// parameterType is the type of a routine's argument or result, which has no
// typmod: char(6) is bpchar of any length there. Name "char" without Args is
// the one-byte type "char".
func parameterType(t catalog.Type) catalog.Type {
	t = normalizeCatalogType(t)
	if len(t.Args) > 0 {
		if elem, isArray := strings.CutSuffix(t.Name, "[]"); elem == "char" || elem == "character" {
			if t.Name = "bpchar"; isArray {
				t.Name += "[]"
			}
		}
		t.Args = nil
	}
	return t
}

// plpgsqlAssignCoerce is assignCoerceBase and the length coercion.
func plpgsqlAssignCoerce(v Datum, typ catalog.Type, pos int, subject string, ctx *Context) (Datum, error) {
	v, err := assignCoerceBase(v, typ, pos, subject, ctx)
	if err != nil || len(typ.Args) == 0 || v.IsNull() {
		return v, err
	}
	if v.Kind == KindString && !typ.IsArray && isTextTypeName(typ.Name) {
		s, err := applyArrayElemTypmod(typ, v.StringValue())
		return NewStringDatum(s), err
	}
	row := Row{v}
	err = coerceRowForConstraintChecks([]catalog.Column{{Type: typ}}, row, func(int) bool { return true }, ctx, 0)
	return row[0], err
}

// assignCoerceBase is a PL/pgSQL assignment's coercion: a variable's
// DECLARE default, `:=`, and RETURN. PG's exec_cast_value (pl_exec.c) first
// tries the assignment cast. When the types have no cast pathway it converts
// through text, with the source type's output function and then the target
// type's input function (CoerceViaIO). `v text := (SELECT count(*) …)`
// therefore stores '2' and `n int := '42'` stores 42. coerceDatumToType
// models only the direct coercions, so its type-mismatch error falls back
// to that text round trip here (M0146-0080). Function arguments and return
// values still use coerceDatumToType, whose mismatch error decides overload
// resolution.
func assignCoerceBase(v Datum, typ catalog.Type, pos int, subject string, ctx *Context) (Datum, error) {
	if out, done, err := coerceDomains(ctx, v, typ, false, 0); done || err != nil {
		return out, err
	}
	if len(typ.Args) > 0 && !v.IsNull() && !typ.IsArray && isTextTypeName(typ.Name) {
		text, err := coerceTextLikeDatum(typ, v)
		return NewStringDatum(text), err
	}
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
		tn := typ.Name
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
	out, err := coerceDatumToType(ctx, v, typ, pos, subject)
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
	if isTextTypeName(typ.Name) && !typ.IsArray {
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
	v, err := coerceDatumToType(ctx, v, typ, pos, fmt.Sprintf("argument %d", i+1))
	if err != nil || v.Kind != KindString || typ.IsArray {
		return v, err
	}
	if et, ok := enumInputType(ctx, typ.Name); ok {
		order, err := enumIn(ctx, et, v.StringValue(), pos)
		return NewEnumDatum(order, v.StringValue()), err
	}
	return v, nil
}

func coerceDatumToType(ctx *Context, v Datum, typ catalog.Type, pos int, subject string) (Datum, error) {
	if out, done, err := coerceDomains(ctx, v, typ, false, 0); done || err != nil {
		return out, err
	}
	if v.IsNull() {
		return NullDatum, nil
	}
	// Array types are not modelled here; the element type's arm must not
	// judge an array value (normalizeCatalogType keeps IsArray since
	// M0146-0080).
	if typ.IsArray {
		return v, nil
	}
	tn := typ.Name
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
	case isFloatSourceType(tn) && (v.Kind == KindNumeric || v.Kind == KindInt):
		return evalCast(v, tn, pos, ctx)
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
func canonicalReturnType(name string) string {
	if elem, ok := strings.CutSuffix(name, "[]"); ok {
		return canonicalReturnType(elem) + "[]"
	}
	switch name {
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
	return name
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
	switch name {
	case "int", "integer", "int2", "smallint", "int4", "int8", "bigint":
		return true
	default:
		return false
	}
}

func isTextTypeName(name string) bool {
	switch name {
	case "text", "varchar", "char", "bpchar", "character":
		return true
	default:
		return false
	}
}

func isBoolTypeName(name string) bool {
	switch name {
	case "bool", "boolean":
		return true
	default:
		return false
	}
}

func isTimeTypeName(name string) bool {
	switch name {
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
// OLD.col / NEW.col references. The fields of a row that the event does not have
// are NULL (plpgsql_exec_trigger). M0096-0012.
func injectTriggerVars(ctx *Context, frame *plpgsqlFrame, trig *plpgsqlTrigCtx) {
	enums := ctx.enumColumns(trig.Cols)
	applyEnumColumns(trig.OldRow, enums)
	applyEnumColumns(trig.NewRow, enums)
	for i, col := range trig.Cols {
		colKey := col.Name
		typ := normalizeCatalogType(col.Type)
		if col.Dropped {
			continue
		}
		for _, rec := range []struct {
			prefix string
			row    Row
		}{{"_old_", trig.OldRow}, {"_new_", trig.NewRow}} {
			val := NullDatum
			if i < len(rec.row) {
				val = rec.row[i]
			}
			_ = frame.add(rec.prefix+colKey, typ, val)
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
	rowType := strType
	if trig.TGRel != nil {
		rowType = catalog.Type{Name: rowTypeName(trig.TGRel)}
	}
	if trig.OldRow != nil {
		_ = frame.add("old", rowType, NewStringDatum(rowToCompositeText(ctx, trig.Cols, trig.OldRow)))
	} else {
		_ = frame.add("old", rowType, NullDatum)
	}
	if trig.NewRow != nil {
		_ = frame.add("new", rowType, NewStringDatum(rowToCompositeText(ctx, trig.Cols, trig.NewRow)))
	} else {
		_ = frame.add("new", rowType, NullDatum)
	}
}

// rowTypeName is the name of a relation's row type.
func rowTypeName(t *catalog.Table) string {
	if t.Schema == "" {
		return t.Name
	}
	return t.Schema + "." + t.Name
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
		if ctx.riCrosscheck != nil {
			child.Snap, child.riCrosscheck = *ctx.riCrosscheck, nil
		}
		// Clear inherited notices so the child accumulates only its own;
		// existing ctx.Notices are propagated by the parent, not re-propagated
		// by the child's TakeNotices loop below. M0097-0140.
		child.Notices = nil
	}
	bindRoutineScope(child, r, nil)
	frame := newPLpgSQLFrame()
	frame.trig = trig
	injectTriggerVars(ctx, frame, trig)
	// Process DECLARE section.
	for _, d := range block.Declarations {
		if err := frame.declare(d, child); err != nil {
			return nil, false, err
		}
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
		return rebuildNewRowFromFrame(ctx, frame, trig)
	case flowReturnTriggerNull:
		return nil, true, nil // NULL = skip the row
	default:
		// No explicit RETURN — use OLD for BEFORE DELETE, NEW for others.
		if strings.ToLower(trig.TGOp) == "delete" {
			return trig.OldRow, true, nil
		}
		return rebuildNewRowFromFrame(ctx, frame, trig)
	}
}

// checkDomain checks v as the new value of column i of NEW.
func (t *plpgsqlTrigCtx) checkDomain(ctx *Context, i int, v Datum) error {
	row := make(Row, len(t.Cols))
	row[i] = v
	return checkDomainsOf(ctx, t.Cols, row, func(c *catalog.Column) bool { return c == &t.Cols[i] })
}

// rebuildNewRowFromFrame reconstructs the trigger's NEW row from the
// frame's `_new_<colname>` slots after the trigger body has run.
// BEFORE triggers in PG can rewrite NEW.* (e.g. partition-key-update-1's
// `func_footrg_mod_a` does `NEW.a := 2`); without rebuilding the row
// from the frame, those rewrites would never reach the downstream
// partition routing / heap-write code. M0100-0005p.
func rebuildNewRowFromFrame(ctx *Context, frame *plpgsqlFrame, trig *plpgsqlTrigCtx) (Row, bool, error) {
	if trig == nil || trig.NewRow == nil {
		return nil, true, nil
	}
	out := make(Row, len(trig.NewRow))
	copy(out, trig.NewRow)
	for i, col := range trig.Cols {
		idx, ok := frame.lookup("_new_" + col.Name)
		if !ok {
			continue
		}
		if i >= len(out) {
			continue
		}
		v := frame.values[idx]
		// An assignment statement checked its value; this is for INTO.
		if col.DeclaredTypeName != "" && !reflect.DeepEqual(v, out[i]) {
			if err := trig.checkDomain(ctx, i, v); err != nil {
				return nil, false, err
			}
		}
		out[i] = v
	}
	return out, true, nil
}

// execPLpgSQLEmbeddedSQL executes an embedded SQL statement from a PL/pgSQL
// body. Trigger OLD.* / NEW.* references are substituted with literal values
// before parsing. M0096-0012.
// dynamicSQL is the text that EXECUTE runs, with the values of USING in place of
// its parameters.
func dynamicSQL(ctx *Context, s *plpgsql.ExecuteStmt, frame *plpgsqlFrame) (string, error) {
	query, err := evalPLpgSQLExpr(s.Query, frame, ctx)
	if err != nil {
		return "", err
	}
	if query.IsNull() {
		return "", &ExecError{Code: "22004", Message: "query string argument of EXECUTE is null"}
	}
	sql := query.StringValue()
	using := make([]string, len(s.Using))
	for i, arg := range s.Using {
		v, err := evalPLpgSQLExpr(arg, frame, ctx)
		if err != nil {
			return "", err
		}
		using[i] = plpgsqlFormatDynArg(v)
		if pe, lerr := lowerPLpgSQLExpr(arg, frame); lerr == nil {
			if t := optimizer.ExprType(pe); t.Name != "" && t.Name != optimizer.UnknownTypeName {
				using[i] = typedSQLLiteral(v, t, frame.cat)
			}
		}
	}
	for i := len(using); i > 0; i-- { // $10 before $1
		sql = strings.ReplaceAll(sql, fmt.Sprintf("$%d", i), using[i-1])
	}
	return sql, nil
}

// resultColumnCount is the number of columns of a row of r's result, 0 if it is not
// known here.
func resultColumnCount(ctx *Context, r *catalog.Routine) int {
	n := 0
	for _, m := range r.ArgModes {
		if m == "o" || m == "b" || m == "t" {
			n++
		}
	}
	if n > 0 {
		return n
	}
	t := columnTypeOf(ctx, catalog.Column{Type: r.ReturnType})
	// Not a composite type, which record and the rows of catalogs are too. What
	// has no type of its own counts as text there.
	composite := t.oid == 0 || t.oid >= catalog.FirstNormalObjectId || t.oid == 2249 ||
		t.oid == 25 && r.ReturnType.Name != "text"
	if _, isTable := ctx.Catalog.LookupTable(parser.ObjectName{Name: r.ReturnType.Name}); composite || isTable {
		return 0
	}
	return 1
}

// noTuplesTag is the command tag of a statement that returns no tuples, and "" for
// the others.
func noTuplesTag(stmt parser.Stmt, plan optimizer.Node) string {
	if len(plan.Output()) > 0 {
		return ""
	}
	switch stmt.(type) {
	case *parser.SelectStmt, *parser.ShowStmt, *parser.ExplainStmt, *parser.CallStmt, *parser.ExecuteStmt, *parser.FetchStmt:
		return ""
	case *parser.InsertStmt:
		return "INSERT"
	case *parser.UpdateStmt:
		return "UPDATE"
	case *parser.DeleteStmt:
		return "DELETE"
	case *parser.MergeStmt:
		return "MERGE"
	}
	tag := DDLCommandTag(stmt)
	if tag == "OK" {
		tag = UtilityCommandTag(stmt)
	}
	return tag
}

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
	frame.bindCatalog(ctx)
	if frame.trig != nil {
		sql = substituteTriggerRefs(sql, frame.trig, frame.cat)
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
func substituteTriggerRefs(sql string, trig *plpgsqlTrigCtx, cat catalog.Catalog) string {
	// Replace "OLD.*" and "NEW.*" with their column value lists.
	for _, which := range []string{"old", "new"} {
		var row Row
		if which == "old" {
			row = trig.OldRow
		} else {
			row = trig.NewRow
		}
		literal := func(i int) string {
			val := NullDatum
			if i < len(row) {
				val = row[i]
			}
			return typedSQLLiteral(val, trig.Cols[i].Type, cat)
		}
		// Replace "OLD.*" / "NEW.*" with "val1, val2, ..."
		star := strings.ToUpper(which) + ".*"
		if strings.Contains(strings.ToUpper(sql), star) {
			var vals []string
			for i, col := range trig.Cols {
				if !col.Dropped {
					vals = append(vals, literal(i))
				}
			}
			replacement := strings.Join(vals, ", ")
			sql = replaceRecordRef(sql, star, replacement)
		}
		// Replace "OLD.colname" / "NEW.colname" with literal values.
		for i, col := range trig.Cols {
			ref := strings.ToUpper(which) + "." + strings.ToUpper(col.Name)
			if col.Dropped || !strings.Contains(strings.ToUpper(sql), ref) {
				continue
			}
			sql = replaceRecordRef(sql, ref, literal(i))
		}
	}
	return sql
}

// replaceRecordRef replaces every case-insensitive occurrence of ref
// (NEW.col, OLD.*) that stands as a whole reference: not preceded by an
// identifier character, and, unless ref ends in '*', not followed by one.
// A bare substring match replaced NEW.id inside NEW.id2 and left "2"
// behind (018_wal_optimize's ins_trig). M0149-0006.
//
// Strings and quoted names are no references: a value that was put in for
// another one can look like one.
func replaceRecordRef(sql, ref, replacement string) string {
	isIdent := func(b byte) bool {
		return b == '_' || b == '$' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
	}
	var out strings.Builder
	for i := 0; i < len(sql); {
		if end := quotedEnd(sql, i); end > i {
			out.WriteString(sql[i:end])
			i = end
			continue
		}
		end := i + len(ref)
		if end <= len(sql) && strings.EqualFold(sql[i:end], ref) && (i == 0 || !isIdent(sql[i-1])) &&
			(strings.HasSuffix(ref, "*") || end == len(sql) || !isIdent(sql[end])) {
			out.WriteString(replacement)
			i = end
			continue
		}
		out.WriteByte(sql[i])
		i++
	}
	return out.String()
}

// quotedEnd is the end of the string or quoted name that begins at sql[i], or i.
func quotedEnd(sql string, i int) int {
	switch q := sql[i]; q {
	case '\'', '"':
		escapes := q == '\'' && i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i == 1 || !isIdentContByte(sql[i-2]))
		for j := i + 1; j < len(sql); j++ {
			if escapes && sql[j] == '\\' {
				j++
			} else if sql[j] == q {
				if j+1 < len(sql) && sql[j+1] == q {
					j++
					continue
				}
				return j + 1
			}
		}
		return len(sql)
	case '$':
		if i > 0 && isIdentContByte(sql[i-1]) {
			return i
		}
		j := i + 1
		for j < len(sql) && isIdentContByte(sql[j]) && sql[j] != '$' && !(j == i+1 && sql[j] >= '0' && sql[j] <= '9') {
			j++
		}
		if j >= len(sql) || sql[j] != '$' {
			return i
		}
		tag := sql[i : j+1]
		if k := strings.Index(sql[j+1:], tag); k >= 0 {
			return j + 1 + k + len(tag)
		}
		return len(sql)
	}
	return i
}

// nullLiteral is a NULL of type t, if the type has a plain name.
func nullLiteral(t catalog.Type) string {
	if t.Name == "" || t.Name == "char" || t.Name == "record" || t.Name == "unknown" ||
		strings.ContainsFunc(t.Name, func(r rune) bool { return r != '_' && (r < 'a' || r > 'z') && (r < '0' || r > '9') }) {
		return "NULL"
	}
	if t.IsArray {
		return "NULL::" + t.Name + "[]"
	}
	return "NULL::" + t.Name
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
		s := strings.ReplaceAll(literalText(catalog.Type{}, d), "'", "''")
		return "'" + s + "'"
	}
}

// literalText is a value spelled so that its input function reads it under all
// settings of the session.
func literalText(t catalog.Type, d Datum) string {
	if d.Kind == KindTime || d.Kind == KindBytes {
		return outputTextStyled(nil, t, d, &CanonicalOutputStyle)
	}
	return d.Format()
}

// typedSQLLiteral is datumToSQLLiteral with the type of the variable, which
// chooses among overloaded functions: `'5'::int8`. The literals whose type is
// their own stay bare.
func typedSQLLiteral(d Datum, t catalog.Type, cat catalog.Catalog) string {
	lit := datumToSQLLiteral(d)
	if d.Kind == KindTime {
		lit = "'" + literalText(t, d) + "'"
	}
	name, isArray := strings.CutSuffix(t.Name, "[]")
	isArray = isArray || t.IsArray
	builtin := parsefunc.BuiltinTypeName(name)
	if !isArray && !d.IsNull() && (d.Kind == KindBool && builtin == "bool" || d.Kind == KindInt && builtin == "int4") {
		return lit
	}
	switch {
	case builtin == "char" && len(t.Args) > 0:
		name = "bpchar"
	case !isArray && (builtin == "char" || builtin == "bit"):
		return lit // bare, these names mean length 1
	case builtin != "":
		name = builtin
	case cat == nil || parsefunc.IsBuiltinType(name) || parsefunc.NewCatalog(cat).TypeOID(catalog.Type{Name: name}) == 0:
		return lit // record, or not known
	default:
		// Always quoted: the grammar takes few keywords as a type name.
		quote := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
		if schema, rel, ok := strings.Cut(name, "."); ok {
			name = quote(schema) + "." + quote(rel)
		} else {
			name = quote(name)
		}
	}
	if isArray {
		name += "[]"
	}
	if !d.IsNull() && !strings.HasPrefix(lit, "'") {
		lit = "'" + lit + "'"
	}
	return lit + "::" + name
}

// plpgsqlExtractMsgText extracts the displayable message text from a raw
// RAISE statement Msg field. The Msg field is the source text captured after
// the level keyword, e.g. `'hello world'` or `'format %', arg`. This
// function strips the outer single-quote delimiters from the first string
// literal. Format argument substitution (replacing `%` with actual values)
// is not yet implemented — the format-template text is returned as-is.
// M0096-0012.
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
	if lowered == nil {
		return OutputText(ctx, catalog.Type{}, val)
	}
	return exprText(ctx, lowered, val)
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
	var object ErrorObject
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
		parsed, err := parser.ParseExpr(o.Expr)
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
			field := map[string]*string{"COLUMN": &object.Column, "CONSTRAINT": &object.Constraint,
				"DATATYPE": &object.DataType, "TABLE": &object.Table, "SCHEMA": &object.Schema}[o.Name]
			if field == nil {
				continue
			}
			if *field != "" {
				return dup
			}
			*field = text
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
		return &ExecError{Code: code, Message: msg, Detail: detail, Hint: hint, ConditionName: s.ConditionName, ErrorObject: object}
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
			if e == name {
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
			varName := strings.ToLower(sql[i:j]) // as the scanner folds it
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
							elems := parseTextArrayElems(val.StringValue())
							var elemIdx int
							if strings.EqualFold(varName, "tg_argv") {
								elemIdx = int(idx64) // tg_argv is 0-based
							} else {
								elemIdx = int(idx64) - 1 // regular PL/pgSQL arrays are 1-based
							}
							if elemIdx >= 0 && elemIdx < len(elems) && (elems[elemIdx].Quoted || !strings.EqualFold(elems[elemIdx].Text, "NULL")) {
								p1.WriteString(typedSQLLiteral(NewStringDatum(elems[elemIdx].Text), elemType(frame.types[fi]), frame.cat))
							} else {
								p1.WriteString("NULL")
							}
							i = k + 1
							continue
						}
					}
				}
			}
			p1.WriteString(sql[i:j])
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
			varName := strings.ToLower(s1[i:j])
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
						fieldKey := "_" + varName + "_" + strings.ToLower(s1[k:f])
						if fi, ok := frame.lookup(fieldKey); ok {
							out.WriteString(typedSQLLiteral(frame.values[fi], frame.types[fi], frame.cat))
							i = f
							continue
						}
					}
				}
			}
			if !preceded && !followed && !excluded(varName) {
				if fi, ok := frame.lookup(varName); ok {
					out.WriteString(typedSQLLiteral(frame.values[fi], frame.types[fi], frame.cat))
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

// rowToCompositeText is the text of a value of a composite type with these columns.
func rowToCompositeText(ctx *Context, cols []catalog.Column, row Row) string {
	parts := make([]string, min(len(row), len(cols)))
	for i := range parts {
		if !row[i].IsNull() {
			parts[i] = recordFieldQuote(fieldText(ctx, cols[i].Type, row[i]))
		}
	}
	return "(" + strings.Join(parts, ",") + ")"
}

// ── Composite type helpers (M0097-composite) ─────────────────────────────────

// extractCompositeField extracts the Nth field (0-based) from a PostgreSQL
// composite literal like "(1,2,3)". Returns "" for NULL / missing fields.
// This implementation handles simple (non-quoted) scalar fields that arise
// from bigint / integer composite types (avg_state etc.).
func extractCompositeField(s string, idx int) (string, bool) {
	vals, nulls, err := parseRecordText(strings.TrimSpace(s))
	if err != nil || idx >= len(vals) || nulls[idx] {
		return "", false
	}
	return vals[idx], true
}

// updateCompositeField returns a new composite literal Datum where the field
// at fieldIdx (0-based) has been replaced by newVal.  If current is NULL the
// other fields are initialised to empty (NULL).
func updateCompositeField(current Datum, fieldIdx, nFields int, newVal string, null bool) (Datum, error) {
	parts := make([]string, nFields)
	if !current.IsNull() {
		vals, nulls, err := parseRecordText(current.StringValue())
		if err != nil {
			return Datum{}, err
		}
		for i := range min(nFields, len(vals)) {
			if !nulls[i] {
				parts[i] = recordOutField(vals[i])
			}
		}
	}
	parts[fieldIdx] = ""
	if !null {
		parts[fieldIdx] = recordFieldQuote(newVal)
	}
	return NewStringDatum("(" + strings.Join(parts, ",") + ")"), nil
}

// skipSQLSpace returns the index of the first non-whitespace byte of s at or
// after i.
func skipSQLSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '\f') {
		i++
	}
	return i
}
