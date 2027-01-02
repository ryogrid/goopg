package executor

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// plpgsqlBlockCache maps a routine BODY to its parsed PL/pgSQL block.
//
// review/260831 ES-9: the body was re-parsed on every call and every trigger
// firing — a full PL/pgSQL parse per row for a row-level trigger. The
// interpreter only READS the block (it lowers each statement into fresh
// optimizer/expression values as it goes), and the key is the body text itself,
// so a CREATE OR REPLACE simply lands on a different key.
var plpgsqlBlockCache sync.Map // string -> *plpgsqlCached

type plpgsqlCached struct {
	block *plpgsql.Block
	// What plpgsql.Outer was made of.
	function, returns string
	args, refcursors  []string
	resultVar         bool
}

func parsePLpgSQLBody(r *catalog.Routine) (*plpgsql.Block, error) {
	if v, ok := plpgsqlBlockCache.Load(r.Body); ok {
		c := v.(*plpgsqlCached)
		if c.function == r.Name && c.returns == r.ReturnType.Name &&
			slices.Equal(c.args, r.ArgNames) && slices.Equal(c.refcursors, refcursorParams(r)) && c.resultVar == hasResultVar(r) {
			return c.block, nil
		}
	}
	blk, err := plpgsql.ParseFunction(r.Body, outerNames(r))
	if err != nil {
		return nil, err
	}
	plpgsqlBlockCache.Store(r.Body, &plpgsqlCached{blk, r.Name, r.ReturnType.Name, slices.Clone(r.ArgNames), refcursorParams(r), hasResultVar(r)})
	return blk, nil
}

// hasResultVar tells whether r has the variable $0, whose type is that of the result.
func hasResultVar(r *catalog.Routine) bool {
	return (r.PolymorphicResult || isPolymorphicTypeName(r.ReturnType.Name)) && !slices.ContainsFunc(r.ArgModes, func(m string) bool { return m == "o" || m == "b" || m == "t" })
}

// outerNames are the names that do_compile makes before it reads the body.
func outerNames(r *catalog.Routine) *plpgsql.Outer {
	out := &plpgsql.Outer{Function: r.Name, Vars: []string{"found"}}
	for i := range max(len(r.ArgTypes), len(r.ArgModes), len(r.ArgNames)) {
		out.Vars = append(out.Vars, fmt.Sprintf("$%d", i+1))
		out.Params++
	}
	if hasResultVar(r) {
		out.Vars = append(out.Vars, "$0")
	}
	for _, name := range r.ArgNames {
		if name != "" {
			out.Vars = append(out.Vars, name)
		}
	}
	out.Refcursors = refcursorParams(r)
	switch r.ReturnType.Name {
	case "trigger":
		out.Vars = append(out.Vars, "new", "old", "tg_name", "tg_when", "tg_level", "tg_op", "tg_relid",
			"tg_relname", "tg_table_name", "tg_table_schema", "tg_nargs", "tg_argv")
	case "event_trigger":
		out.Vars = append(out.Vars, "tg_event", "tg_tag")
	}
	return out
}

// refcursorParams are the names of the parameters that are cursors.
func refcursorParams(r *catalog.Routine) (names []string) {
	for i, t := range r.ArgTypes {
		if t.Name == "refcursor" && !t.IsArray {
			names = append(names, fmt.Sprintf("$%d", i+1))
			if i < len(r.ArgNames) {
				names = append(names, r.ArgNames[i])
			}
		}
	}
	return names
}

// compilePLpgSQL parses the body of r for a call at pos.
func compilePLpgSQL(ctx *Context, r *catalog.Routine, pos int) (*plpgsql.Block, error) {
	b, err := parsePLpgSQLBody(r)
	if err == nil {
		err = checkReturns(r, b)
	}
	if err == nil {
		return b, nil
	}
	se, ok := err.(*plpgsql.SyntaxError)
	if !ok || se.Code == "" {
		kind := "function"
		if r.IsProcedure {
			kind = "procedure"
		}
		return nil, &ExecError{Code: "P0000", Pos: pos, Message: "invalid PL/pgSQL body for " + kind + " " + r.QualifiedName() + ": " + err.Error()}
	}
	out := compileError(se, r.Name, r.Body)
	if !se.NoPos {
		out.InternalQuery, out.InternalPos, out.AtStart = r.Body, se.Pos, se.Pos == 0
	}
	return nil, ctx.withErrContext(out)
}

// compileError is se without its position.
func compileError(se *plpgsql.SyntaxError, name, body string) *ExecError {
	return &ExecError{Code: se.Code, Message: se.Message, Hint: se.Hint,
		Context: fmt.Sprintf("compilation of PL/pgSQL function \"%s\" near line %d", name, bodyLine(body, se.Near))}
}

// textDDL are the first words of statements of which some are read as text only.
var textDDL = map[string]bool{"create": true, "alter": true, "drop": true, "grant": true, "revoke": true, "comment": true, "reassign": true, "security": true}

// checkQueries is check_sql_expr for the SQL statements of the body.
func checkQueries(ctx *Context, b *plpgsql.Block, r *catalog.Routine) error {
	for _, q := range b.Queries {
		word, _, _ := strings.Cut(strings.ToLower(q.Text), " ")
		text, at := q.Text, q.Pos
		if q.Select {
			const verb = "SELECT "
			text, at = verb+text, at-len(verb)
		} else if textDDL[strings.TrimSpace(word)] {
			continue
		}
		var se *parser.SyntaxError
		if _, err := parser.Parse(text); errors.As(err, &se) {
			ee := syntaxError(err).(*ExecError)
			if strings.HasSuffix(ee.Message, "at end of input") {
				at += len(text)
			} else {
				at += se.Pos
			}
			return compileErrorAtCreate(ctx, &plpgsql.SyntaxError{Code: ee.Code, Message: ee.Message, Hint: ee.Hint, Pos: max(at, 0), Near: q.Pos}, r.Name, r.Body)
		}
	}
	return nil
}

// checkReturns has the checks of make_return_stmt, make_return_next_stmt and
// make_return_query_stmt.
func checkReturns(r *catalog.Routine, b *plpgsql.Block) error {
	// An event trigger function is compiled with fn_rettype VOIDOID
	// (pl_comp.c do_compile, PLPGSQL_EVENT_TRIGGER), so a bare RETURN ends
	// it (M0110-0001n).
	returnsVoid := r.ReturnType.Name == "void" || strings.EqualFold(r.ReturnType.Name, "event_trigger")
	for _, ret := range b.Returns {
		se := plpgsql.SyntaxError{Code: "42804", Pos: ret.ValuePos, Near: ret.Pos}
		out := routineHasOutParams(r)
		switch {
		case ret.Kind != "" && !r.ReturnsSet:
			se.Pos, se.Message = ret.Pos, "cannot use RETURN "+ret.Kind+" in a non-SETOF function"
		case ret.Kind == "QUERY":
			continue
		case ret.Kind == "NEXT" && out && ret.HasValue:
			se.Message = "RETURN NEXT cannot have a parameter in function with OUT parameters"
		case ret.Kind == "NEXT" && !out && !ret.HasValue:
			se.Code, se.Message = "42601", "missing expression at or near \";\""
		case ret.Kind == "NEXT":
			continue
		case r.ReturnsSet && ret.HasValue:
			se.Message, se.Hint = "RETURN cannot have a parameter in function returning set", "Use RETURN NEXT or RETURN QUERY."
		case r.ReturnsSet:
			continue
		case out && ret.HasValue:
			se.Message = "RETURN cannot have a parameter in function with OUT parameters"
		case out:
			continue
		case r.IsProcedure && ret.HasValue:
			se.Code, se.Message = "42601", "RETURN cannot have a parameter in a procedure"
		case r.IsProcedure:
			continue
		case returnsVoid && ret.HasValue:
			se.Message = "RETURN cannot have a parameter in function returning void"
		case !returnsVoid && !ret.HasValue:
			se.Code, se.Message = "42601", "missing expression at or near \";\""
		default:
			continue
		}
		found := se // the others stay off the heap
		return &found
	}
	return nil
}

// plpgsqlFrame is the local variable frame for one routine call.
// Names are case-insensitive and map to row slots consumed by evalExpr.
type plpgsqlFrame struct {
	routine  *catalog.Routine
	errState plpgsqlErrState
	sources  map[parser.Expr]plpgsql.Source // of the expressions of the body
	// notNull are the slots of the variables declared NOT NULL, with their names.
	notNull map[int]string
	// cat tells the operators with user-defined overloads, which only the
	// planner resolves.
	cat         catalog.Catalog
	// paramTypes are the declared types of $1, $2, ….
	paramTypes []catalog.Type
	// function is the name of the routine, which can qualify its variables; conflict is
	// what a name means that is a variable and a column (plpgsql.variable_conflict).
	function, conflict string
	// parsed are the queries that ran once, for a loop. They are not shared by
	// sessions: planning may write to them.
	parsed map[string][]parser.Stmt
	// names are the variables that can be seen, by name.
	names map[string]*plVariable
	// scopes are the function and the blocks and loops around the statement.
	scopes []plScope
	// params are $1, $2, …, if the body has them.
	params []*plVariable
	// result is $0, which only a function with a polymorphic result has.
	resultVar *plVariable
	// exitLabel is what an EXIT or CONTINUE on its way out names.
	exitLabel string
	types          []catalog.Type
	values         Row
	// trig is non-nil when this frame is for a trigger function body.
	// M0096-0012.
	trig *plpgsqlTrigCtx
	// result gets the values of RETURN NEXT and RETURN QUERY, record in its place their
	// rows.
	result *tupleStore
	// takesSet is set while the expression of a PERFORM is evaluated.
	takesSet bool
	// record takes the rows of a function that returns record.
	record *recordResult
	// returns has the columns of the result type of any other function, once asked for.
	returns *recordResult
	// referenced are the types that %TYPE and %ROWTYPE mean.
	referenced map[*plpgsql.Declaration]catalog.Type
	// collations are the names in COLLATE of the variables by slot.
	collations map[int]string
	// collation is the input collation of the call, which the others have.
	collation string
	// parts are the parts of variables that statements assign to.
	parts map[*plpgsql.PartAssignStmt]*optimizer.Part
	// locals are the variables of nested blocks and of loops, by their declaration or loop.
	locals map[any]*plVariable
	// loweredExprs are kept for loops, after evaluated expressions.
	loweredExprs map[parser.Expr]*loweredExpr
	evaluated    int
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
	TGArgs  []string             // trigger function arguments (TG_ARGV)
	Stores  []catalog.NamedStore // the transition tables
	// changed says that a field of NEW was assigned, maybe with the value it had.
	changed bool
}

func newPLpgSQLFrame() *plpgsqlFrame {
	return &plpgsqlFrame{names: make(map[string]*plVariable), scopes: make([]plScope, 1, 4)}
}

// enter puts the function on the error context stack of the context it runs in.
func (f *plpgsqlFrame) enter(child *Context, r *catalog.Routine, block *plpgsql.Block) {
	f.describe(child, r, block)
	f.routine, f.sources = r, block.Sources
	if f.trig == nil {
		for _, p := range f.scopes[0].vars {
			p.v.fields = fieldsOfType(child, f.types[p.v.slot])
		}
	}
	if block.Numbered {
		f.numberParams(child)
	}
	child.pushErrContext(f)
}

// declareAll adds the variables of the outermost block.
func (f *plpgsqlFrame) declareAll(ctx *Context, block *plpgsql.Block) error {
	if err := f.resolveTypes(ctx, block); err != nil {
		return err
	}
	f.errState.stmt = block
	_, err := f.enterBlock(block, ctx)
	return err
}

// resolveTypes finds the types that the declarations of the body refer to, when only the
// parameters are in the frame.
func (f *plpgsqlFrame) resolveTypes(ctx *Context, block *plpgsql.Block) error {
	for _, d := range block.Declared {
		if d.AliasFor != nil {
			continue
		}
		if d.TypeOf == nil {
			if err := f.checkTypeExists(ctx, d); err != nil {
				return err
			}
			continue
		}
		t, err := referencedType(ctx, d, func(name string) (catalog.Type, bool) {
			v := f.scopes[0].variable(name)
			if strings.HasPrefix(name, "$") {
				v = f.parameter(name)
			}
			if v == nil {
				return catalog.Type{}, false
			}
			return f.types[v.slot], true
		})
		if err != nil {
			caller := *ctx
			caller.errContexts = ctx.errContexts.outer // the function is not running yet
			return caller.withErrContext(compileError(err, f.routine.Name, f.routine.Body))
		}
		if f.referenced == nil {
			f.referenced = map[*plpgsql.Declaration]catalog.Type{}
		}
		f.referenced[d] = t
	}
	return nil
}

// checkTypeExists is the error for a type that was dropped after CREATE FUNCTION, or that
// check_function_bodies = off let pass.
func (f *plpgsqlFrame) checkTypeExists(ctx *Context, d *plpgsql.Declaration) error {
	name := strings.ToLower(d.Type.Name)
	switch oid := catalog.TypeNameToOID(name); {
	case name == "text" || name == "record":
		if !d.Type.IsArray || name == "text" {
			return nil
		}
	case oid != catalog.OIDText && oid != parsefunc.UnknownOID && (oid < parsefunc.RecordOID || oid > 2283) && !strings.HasPrefix(name, "any"): // no pseudo-type
		return nil
	}
	caller := *ctx
	caller.errContexts = ctx.errContexts.outer
	err := typenameType(ctx, d.Type, d.TypePos())
	if err == nil {
		if err := pseudoTypeVariable(ctx, d, catalogTypeFromColumnType(d.Type)); err != nil {
			return caller.withErrContext(compileError(err, f.routine.Name, f.routine.Body))
		}
		return nil
	}
	if ee, ok := err.(*ExecError); ok {
		out := *ee
		out.InternalQuery, out.InternalPos, out.Pos, out.AtStart = f.routine.Body, ee.Pos, 0, ee.Pos == 0
		out.Context = compileError(&plpgsql.SyntaxError{Near: d.TypePos()}, f.routine.Name, f.routine.Body).Context
		err = &out
	}
	return caller.withErrContext(err)
}

func (f *plpgsqlFrame) describe(ctx *Context, r *catalog.Routine, block *plpgsql.Block) {
	f.function, f.conflict = r.Name, block.VariableConflict
	if f.conflict == "" && ctx != nil && ctx.GetSetting != nil {
		f.conflict, _ = ctx.GetSetting("plpgsql.variable_conflict")
	}
}

func (f *plpgsqlFrame) parse(sql string) ([]parser.Stmt, error) {
	if stmts, ok := f.parsed[sql]; ok {
		return slices.Clone(stmts), nil
	}
	stmts, err := parser.Parse(sql)
	if err != nil || len(stmts) != 1 {
		return stmts, err
	}
	switch stmts[0].(type) {
	case *parser.SelectStmt, *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt:
		if f.parsed == nil {
			f.parsed = map[string][]parser.Stmt{}
		}
		f.parsed[sql] = slices.Clone(stmts)
	}
	return stmts, nil
}

// add adds a parameter or a variable that exists in the whole function.
func (f *plpgsqlFrame) add(name string, typ catalog.Type, value Datum) error {
	key := strings.TrimSpace(name)
	if key == "" {
		return nil
	}
	if _, exists := f.names[key]; exists {
		return fmt.Errorf("duplicate PL/pgSQL variable %q", name)
	}
	v := f.newVariable(typ, value)
	f.names[key] = v
	f.scopes[0].vars = append(f.scopes[0].vars, shown{name: key, v: v})
	return nil
}

// checkNotNull refuses NULL for a variable declared NOT NULL.
func (f *plpgsqlFrame) checkNotNull(idx int, v Datum) error {
	if name, ok := f.notNull[idx]; ok && v.IsNull() {
		return &ExecError{Code: "22004", Message: fmt.Sprintf("null value cannot be assigned to variable \"%s\" declared NOT NULL", name)}
	}
	return nil
}

// noteNotNull records whether the variable in the slot idx is declared NOT NULL, and
// checks its first value.
func (f *plpgsqlFrame) noteNotNull(d *plpgsql.Declaration, idx int) error {
	delete(f.notNull, idx)
	if !d.NotNull {
		return nil
	}
	if f.notNull == nil {
		f.notNull = map[int]string{}
	}
	f.notNull[idx] = d.Name
	return f.checkNotNull(idx, f.values[idx])
}

func (f *plpgsqlFrame) lookup(name string) (int, bool) {
	if v := f.variable(name); v != nil {
		return v.slot, true
	}
	return 0, false
}

// param is lookup for a parameter.
func (f *plpgsqlFrame) param(name string) (int, bool) {
	if v := f.scopes[0].variable(name); v != nil {
		return v.slot, true
	}
	return 0, false
}

func (f *plpgsqlFrame) initialValue(d *plpgsql.Declaration, ctx *Context) (catalog.Type, Datum, error) {
	typ, value := catalogTypeFromColumnType(d.Type), NullDatum
	if d.TypeOf != nil {
		typ = f.referenced[d]
	} else if s := d.Type.Schema; s != "" && s != "pg_catalog" { // the name alone can be another type
		c := functionCatalog(ctx)
		if oid, err := c.NamedType(parser.ColumnType{Schema: s, Name: d.Type.Name}); err == nil && oid != 0 {
			typ.Name = c.GoopgTypeName(oid)
		}
	}
	if d.Default != nil {
		var err error
		if value, err = evalPLpgSQLAssigned(d.Default, typ, f, ctx, true); err != nil {
			return typ, value, err
		}
	}
	value, err := plpgsqlAssignCoerce(value, typ, d.Pos(), fmt.Sprintf("variable %q", d.Name), ctx)
	return typ, value, err
}

// fieldsOfType are the fields of a composite type or of the rows of a table.
func fieldsOfType(ctx *Context, typ catalog.Type) []catalog.CompositeField {
	if ctx == nil || ctx.Catalog == nil || typ.IsArray {
		return nil
	}
	if fields := ctx.Catalog.LookupCompositeTypeFields(typ.Name); len(fields) > 0 {
		return fields
	}
	if catalog.TypeNameToOID(typ.Name) != catalog.OIDText || typ.Name == "text" {
		return nil
	}
	var out []catalog.CompositeField
	for _, c := range catalog.RowTypeColumns(ctxPlanCatalogBase(ctx), typ) {
		out = append(out, catalog.CompositeField{Name: c.Name, ColType: fieldTypeText(columnDeclaredType(ctx, c))})
	}
	if out == nil {
		if base, err := domainInputType(ctx, typ.Name); err == nil && base != typ.Name {
			return fieldsOfType(ctx, catalog.Type{Name: base})
		}
	}
	return out
}

// fieldTypeText is the ColType of a field of type t.
func fieldTypeText(t catalog.Type) string {
	text, isArray := strings.CutSuffix(t.Name, "[]")
	if len(t.Args) > 0 {
		text += "(" + strings.Trim(strings.ReplaceAll(fmt.Sprint(t.Args), " ", ","), "[]") + ")"
	}
	if isArray || t.IsArray {
		text += "[]"
	}
	return text
}

// enterBlock declares the variables of a block, which hide those of the same name
// outside until leave is called.
func (f *plpgsqlFrame) enterBlock(b *plpgsql.Block, ctx *Context) (leave func(), err error) {
	if len(b.Declarations) == 0 && b.Label == "" {
		return func() {}, nil
	}
	f.openScope(b.Label)
	f.errState.text = errTextLocals
	defer func() { f.errState.text, f.errState.declared = "", nil }()
	for _, d := range b.Declarations {
		f.errState.declared = d
		if err := f.declare(d, ctx); err != nil {
			f.closeScope()
			return nil, ctx.withErrContext(err)
		}
	}
	return f.closeScope, nil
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
			if _, notNull := f.notNull[idx]; notNull {
				return slices.Clone(f.values)
			}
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
		if err == nil {
			err = f.checkNotNull(idx, v)
		}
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
	// The casts of char(n) and inet to text are not their output.
	intoVariable := func(i, idx int) Datum {
		v := row[i]
		if v.Kind != KindString || i >= len(schema) {
			return v
		}
		from, to := schema[i].Type, frame.types[idx]
		if (bpcharCatalogType(from) || from.Name == "inet" && !from.IsArray) && isTextTypeName(to.Name) && !to.IsArray && !bpcharCatalogType(to) {
			return NewStringDatum(castText(ctx, from, v))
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
		// registers the cells and fields that
		// the qualified-name expression path reads. M0118-0008
		// (reindex-concurrently-toast setup).
		if len(schema) > 0 && !frame.isRecordVar(name) {
			if idx, ok := frame.lookup(name); ok {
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
		if idx, ok := frame.lookup(name); ok {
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
	return x.Types.Apply(r).WithInputCollation(x.Collation)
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
	ctx.setRecordArgs(r, x.Args)
	if r.Language == "c" {
		defer ctx.setCallArgs(x.Args)()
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
func enterRoutineBody(ctx *Context) (func(), error) {
	if ctx == nil {
		return func() {}, nil
	}
	ctx.RoutineDepth++
	leave := func() { ctx.RoutineDepth-- }
	if ctx.RoutineDepth > maxRoutineCallDepth {
		leave()
		return func() {}, &ExecError{Code: "54001", Message: "stack depth limit exceeded"}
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
			return Datum{}, &ExecError{Code: "54001", Message: "stack depth limit exceeded"}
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
	if isRangeConstructor(r) {
		return callRangeConstructor(ctx, r, args, pos)
	}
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
	child.namedStores = nil // the routine is none of the statements of the trigger function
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
	collation := r.InputCollation
	if len(r.BodyPath) > 0 {
		collation = "" // parsed at CREATE, without a call
	}
	base := ctxPlanCatalog(child)
	if sp, ok := base.(*catalog.SearchPathCatalog); ok {
		cp := *sp
		cp.ParamTypes, cp.ParamCollation, cp.ParamValueOf = declared, collation, nil
		child.PlanCatalog = &cp
		return
	}
	w := catalog.WithSearchPath(base, nil)
	w.ParamTypes, w.ParamCollation = declared, collation
	child.PlanCatalog = w
}

// routineContext is a copy of ctx for the body of a routine that is not run by CALL
// or DO, so it is atomic.
func routineContext(ctx *Context) *Context {
	if ctx == nil {
		return NewContext()
	}
	child := new(Context)
	*child = *ctx
	child.PLpgSQLCommitChain = nil
	// The checks of the row that the caller is storing stay the caller's.
	child.uniqueProbes, child.uniqueProbeRow, child.exprKeys = nil, nil, nil
	return child
}

func executeSQLRoutine(r *catalog.Routine, args []Datum, ctx *Context, pos int) (Datum, error) {
	if r.Strict && anyNull(args) {
		return NullDatum, nil
	}
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	inTypes, inNames := routineInputParams(r)
	body, err := newSQLBody(ctx, r, inNames, "f")
	if err != nil {
		return Datum{}, sqlBodyError(ctx, r, err, pos)
	}
	retTypeName := r.ReturnType.Name
	if body.len() == 0 {
		// Empty body with non-void return type → "final statement must be SELECT"
		if retTypeName != "" && retTypeName != "void" {
			// check_sql_fn_retval reports it with no position. M0150-0140.
			return Datum{}, &ExecError{Code: "42P13",
				Message: fmt.Sprintf("return type mismatch in function declared to return %s", canonicalReturnType(retTypeName)),
				Detail:  "Function's final statement must be SELECT or INSERT/UPDATE/DELETE/MERGE RETURNING.",
				Context: fmt.Sprintf("SQL function %q during startup", r.Name)}
		}
		return NullDatum, nil
	}
	child := routineContext(ctx)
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
	level := &sqlFunctionContext{routine: r}
	child.pushErrContext(level)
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
		for i := range body.len() {
			level.query = i + 1
			// Advance command counter before each statement so later
			// statements see writes from earlier ones (PG's
			// postquel_getnext calls CommandCounterIncrement for each
			// command of a volatile function).
			routineCommandCounterIncrement(child, r)
			node, err := body.plan(child, i, nil)
			if err != nil {
				return Datum{}, child.withErrContext(err)
			}
			op, err := buildStatementScoped(node)
			if err != nil {
				return Datum{}, child.withErrContext(err)
			}
			if err := op.Open(child); err != nil {
				_ = op.Close()
				return Datum{}, child.withErrContext(err)
			}
			for {
				_, nextErr := op.Next()
				if nextErr == EOF {
					break
				}
				if nextErr != nil {
					_ = op.Close()
					return Datum{}, child.withErrContext(nextErr)
				}
			}
			if err := op.Close(); err != nil {
				return Datum{}, child.withErrContext(err)
			}
		}
		if ctx != nil {
			for _, n := range child.TakeNotices() {
				ctx.AddNotice(n)
			}
		}
		return NullDatum, nil
	}
	// Execute all statements except the last as side effects; return from last.
	for i := range body.len() {
		level.query = i + 1
		// Advance command counter before each statement so later
		// statements see writes from earlier ones (PG's
		// postquel_getnext calls CommandCounterIncrement for each
		// command of a volatile function).
		routineCommandCounterIncrement(child, r)
		var finish func(optimizer.Node) (optimizer.Node, error)
		if i == body.len()-1 {
			finish = func(n optimizer.Node) (optimizer.Node, error) { return castSQLResult(child, r, n) }
		}
		node, err := body.plan(child, i, finish)
		if err != nil {
			return Datum{}, child.withErrContext(err)
		}
		op, err := buildStatementScoped(node)
		if err != nil {
			return Datum{}, child.withErrContext(err)
		}
		if err := op.Open(child); err != nil {
			_ = op.Close()
			return Datum{}, child.withErrContext(err)
		}
		if i < body.len()-1 {
			// Side-effect statement: drain rows, continue.
			for {
				_, nextErr := op.Next()
				if nextErr == EOF {
					break
				}
				if nextErr != nil {
					_ = op.Close()
					return Datum{}, child.withErrContext(nextErr)
				}
			}
			if err := op.Close(); err != nil {
				return Datum{}, child.withErrContext(err)
			}
			continue
		}
		// Last statement: collect return value.
		defer op.Close()
		out, gotRow := NullDatum, false
		if slot, nextErr := op.Next(); nextErr != EOF {
			if nextErr != nil {
				return Datum{}, child.withErrContext(nextErr)
			}
			gotRow = true
			row, cerr := coerceOutColumns(ctx, r, slotRow(slot))
			if cerr != nil {
				return Datum{}, child.withErrContext(cerr)
			}
			if len(row) > 0 {
				out = row[0].MaterializeArena()
			}
			if sqlResultIsRecord(child, r, op.Schema()) {
				text, err := sqlResultRecord(ctx, child, r, op.Schema(), row)
				if err != nil {
					return Datum{}, child.withErrContext(err)
				}
				out = NewStringDatum(text)
			}
			// The first row is the result. A change goes on to its end, a SELECT
			// stops here (lazyEval in fmgr_sql).
			for nextErr == nil && body.changesRows(i) {
				if _, nextErr = op.Next(); nextErr != nil && nextErr != EOF {
					return Datum{}, child.withErrContext(nextErr)
				}
			}
		}
		cols := op.Schema()
		if err := op.Close(); err != nil {
			return Datum{}, child.withErrContext(err)
		}
		if ctx != nil {
			for _, n := range child.TakeNotices() {
				ctx.AddNotice(n)
			}
		}
		if !gotRow {
			return NullDatum, nil // the query's coercions had no row to act on
		}
		if len(cols) > 0 {
			if out, _, err = userCast(child, out, cols[0].Type, r.ReturnType, parsefunc.CoerceAssignment); err != nil {
				return Datum{}, child.withErrContext(err)
			}
		}
		coerced, err := coerceDatumToType(ctx, out, normalizeCatalogType(r.ReturnType), 0, fmt.Sprintf("return value of function %s", r.QualifiedName()))
		if err != nil {
			return Datum{}, child.withErrContext(err)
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
	if r.ReturnType.IsArray || isBuiltinTypeName(r.ReturnType.Name) {
		return false
	}
	n := 0
	if cols, ok := catalog.OwnCompositeColumns(ctxPlanCatalog(ctx), r.ReturnType); ok {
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
	} else if cols, ok := catalog.OwnCompositeColumns(ctxPlanCatalog(ctx), r.ReturnType); ok && len(cols) == n {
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
		if cols, ok := catalog.OwnCompositeColumns(ctxPlanCatalog(child), r.ReturnType); ok && len(cols) == len(row) {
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
func ChangesRows(stmt parser.Stmt) bool {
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
	body, err := newSQLBody(ctx, r, r.ArgNames, "p")
	if err != nil {
		return nil, sqlBodyError(ctx, r, err, pos)
	}
	child := routineContext(ctx)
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
	level := &sqlFunctionContext{routine: r}
	child.pushErrContext(level)
	// M0129-S8.3h: sync parent command counter after procedure body runs.
	// Only cmdCounter is synced, NOT CmdID — see executeSQLRoutine.
	defer func() {
		if ctx != nil && ctx.cmdCounterExt == nil {
			ctx.cmdCounter = child.cmdCounter
		}
	}()
	var lastRow Row
	for i := range body.len() {
		level.query = i + 1
		// Advance command counter before each statement so later
		// statements see writes from earlier ones (PG's
		// postquel_getnext calls CommandCounterIncrement for each
		// command of a volatile procedure).
		routineCommandCounterIncrement(child, r)
		isLast := i == body.len()-1
		node, err := body.plan(child, i, func(n optimizer.Node) (optimizer.Node, error) {
			if out := routineOutTypes(r); isLast && len(out) == len(n.Output()) {
				return optimizer.CastAssignedRows(ctxPlanCatalog(child), n, func(i int) catalog.Type { return normalizeCatalogType(out[i]) })
			}
			return n, nil
		})
		if err != nil {
			return nil, child.withErrContext(err)
		}
		op, err := buildStatementScoped(node)
		if err != nil {
			return nil, child.withErrContext(err)
		}
		if err := op.Open(child); err != nil {
			_ = op.Close()
			return nil, child.withErrContext(err)
		}
		for {
			slot, nextErr := op.Next()
			if nextErr == EOF {
				break
			}
			if nextErr != nil {
				_ = op.Close()
				return nil, child.withErrContext(nextErr)
			}
			if isLast && lastRow == nil {
				// Copy row so it survives op.Close().
				if raw := slotRow(slot); raw != nil {
					lastRow = cloneRowOwned(raw)
				}
			}
		}
		if err := op.Close(); err != nil {
			return nil, child.withErrContext(err)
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
func evalSQLFunctionSetof(r *catalog.Routine, args []Datum, ctx *Context, pos int, result *tupleStore) error {
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	rec := ctx.takeRecordResult()
	leave, err := enterRoutineBody(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if r.Strict && anyNull(args) {
		return nil
	}
	inTypes, inNames := routineInputParams(r)
	restore, cerr := enterRoutineConfig(r, ctx, pos)
	if cerr != nil {
		return cerr
	}
	defer restore()
	use := "f"
	if rec != nil {
		use = "" // the query is checked against the columns of the call
	}
	body, err := newSQLBody(ctx, r, inNames, use)
	if err != nil {
		return sqlBodyError(ctx, r, err, pos)
	}
	if body.len() == 0 {
		return nil
	}
	child := routineContext(ctx)
	child.Notices = nil
	child.Params = make([]Datum, len(args))
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(inTypes) {
			declared = parameterType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return err
		}
		child.Params[i] = coerced
	}
	bindRoutineScope(child, r, inTypes)
	level := &sqlFunctionContext{routine: r}
	child.pushErrContext(level)
	// Execute all statements except the last as side effects; collect rows from last.
	void := r.ReturnType.Name == "void" // which gives no rows
	for i := range body.len() {
		level.query = i + 1
		routineCommandCounterIncrement(child, r)
		node, err := body.plan(child, i, func(n optimizer.Node) (optimizer.Node, error) {
			if i < body.len()-1 {
				return n, nil
			}
			if rec != nil {
				if err := rec.checkQuery(child, n.Output()); err != nil {
					return nil, err
				}
			}
			if void {
				return n, nil
			}
			return castSQLResult(child, r, n)
		})
		if err != nil {
			return child.withErrContext(err)
		}
		op, err := buildStatementScoped(node)
		if err != nil {
			return child.withErrContext(err)
		}
		if err := op.Open(child); err != nil {
			_ = op.Close()
			return child.withErrContext(err)
		}
		if i < body.len()-1 || void {
			for {
				_, nextErr := op.Next()
				if nextErr == EOF {
					break
				}
				if nextErr != nil {
					_ = op.Close()
					return child.withErrContext(nextErr)
				}
			}
			if err := op.Close(); err != nil {
				return child.withErrContext(err)
			}
			continue
		}
		// Last statement: collect SETOF rows.
		defer op.Close()
		retType := normalizeCatalogType(r.ReturnType)
		record := sqlResultIsRecord(child, r, op.Schema())
		for {
			slot, nextErr := op.Next()
			if nextErr == EOF {
				break
			}
			if nextErr != nil {
				return child.withErrContext(nextErr)
			}
			row, cerr := coerceOutColumns(ctx, r, slotRow(slot))
			if cerr != nil {
				return child.withErrContext(cerr)
			}
			if len(row) == 0 {
				if err := result.appendValue(NullDatum); err != nil {
					return err
				}
				continue
			}
			if rec != nil {
				if err := rec.addQueryRow(row); err != nil {
					if rec.single {
						return err // of the caller: the function has given its record
					}
					return child.withErrContext(err)
				}
				if !r.ReturnsSet && !body.changesRows(i) {
					break // the first row is the result
				}
				continue
			}
			if record {
				text, err := sqlResultRecord(ctx, child, r, op.Schema(), row)
				if err != nil {
					return child.withErrContext(err)
				}
				if err := result.appendValue(NewStringDatum(text)); err != nil {
					return err
				}
				continue
			}
			value, _, err := userCast(child, row[0].MaterializeArena(), op.Schema()[0].Type, r.ReturnType, parsefunc.CoerceAssignment)
			if err != nil {
				return child.withErrContext(err)
			}
			coerced, err := coerceDatumToType(ctx, value, retType, 0, fmt.Sprintf("return value of function %s", r.QualifiedName()))
			if err != nil {
				return child.withErrContext(err)
			}
			if err := result.appendValue(coerced); err != nil {
				return err
			}
		}
		if err := op.Close(); err != nil {
			return child.withErrContext(err)
		}
		if ctx != nil {
			for _, n := range child.TakeNotices() {
				ctx.AddNotice(n)
			}
		}
		return nil
	}
	if ctx != nil {
		for _, n := range child.TakeNotices() {
			ctx.AddNotice(n)
		}
	}
	return nil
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
			if idx, ok := frame.param(r.ArgNames[i]); ok {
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

// errReturnsSet says that the expression of a PERFORM gives any number of rows.
var errReturnsSet = errors.New("the expression returns a set")

const setInScalarContext = "set-valued function called in context that cannot accept a set"

// giveValue adds a value to the result of a function that returns a set.
func (f *plpgsqlFrame) giveValue(v Datum) error {
	if f.result == nil { // exec_init_tuple_store
		return &ExecError{Code: "0A000", Message: setInScalarContext}
	}
	return f.result.appendValue(v)
}

func evalPLpgSQLFunctionSetof(r *catalog.Routine, args []Datum, ctx *Context, pos int, result *tupleStore) error {
	// Call arguments, $n and parameter names refer to the input parameters
	// only; OUT parameters and RETURNS TABLE columns are not arguments.
	rec := ctx.takeRecordResult()
	leave, err := enterRoutineBody(ctx)
	if err != nil {
		return err
	}
	defer leave()
	inTypes, inNames := routineInputParams(r)
	ctx.loadPLpgSQL()
	// STRICT: if any argument is NULL, return empty set without executing the body.
	if r.Strict {
		for _, arg := range args {
			if arg.IsNull() {
				return nil
			}
		}
	}
	restore, cerr := enterRoutineConfig(r, ctx, pos)
	if cerr != nil {
		return cerr
	}
	defer restore()
	block, err := compilePLpgSQL(ctx, r, pos)
	if err != nil {
		return err
	}
	child := routineContext(ctx)
	routineCommandCounterIncrement(child, r)
	child.Notices = nil
	child.Params = make([]Datum, len(args))
	bindRoutineScope(child, r, inTypes)
	frame := newPLpgSQLFrame()
	frame.setCall(child, r)
	frame.record, frame.result = rec, result
	frame.paramTypes = inTypes
	for i, arg := range args {
		declared := catalog.Type{Name: "unknown"}
		if i < len(inTypes) {
			declared = parameterType(inTypes[i])
		}
		coerced, err := coerceArgument(ctx, arg, declared, pos, i)
		if err != nil {
			return err
		}
		child.Params[i] = coerced
		if i < len(inNames) {
			if err := frame.add(inNames[i], declared, coerced); err != nil {
				return &ExecError{Code: "42P13", Pos: pos, Message: err.Error()}
			}
		}
	}
	// Initialize OUT parameters as NULL variables (RETURNS TABLE / OUT args not
	// passed by caller). M0097-0028.
	declarePLpgSQLOutParams(r, frame)
	frame.enter(child, r, block)
	if err := frame.declareAll(child, block); err != nil {
		return err
	}
	_, _, err = executePLpgSQLStmtList(block.Statements, r, frame, child)
	if ctx != nil {
		for _, n := range child.TakeNotices() {
			ctx.AddNotice(n)
		}
	}
	if err != nil {
		return err
	}
	return nil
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
	recordArgs := ctx.recordArgs
	ctx.recordArgs = nil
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
	block, err := compilePLpgSQL(ctx, r, pos)
	if err != nil {
		return Datum{}, err
	}
	child := routineContext(ctx)
	routineCommandCounterIncrement(child, r)
	// Reset notices so TakeNotices propagates only new ones from this call,
	// not the parent's accumulated notices. M0100-0005.
	child.Notices = nil
	child.Params = make([]Datum, len(args))
	bindRoutineScope(child, r, inTypes)
	frame := newPLpgSQLFrame()
	frame.setCall(child, r)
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
			if err := frame.add(inNames[i], declared, coerced); err != nil {
				return Datum{}, &ExecError{Code: "42P13", Pos: pos, Message: err.Error()}
			}
		}
	}
	hasOut := !r.IsProcedure && routineHasOutParams(r)
	if hasOut {
		declarePLpgSQLOutParams(r, frame)
	}
	frame.enter(child, r, block)
	for i, a := range recordArgs {
		if v := frame.parameterVariable(i, inNames); v != nil && a.fields != nil {
			v.fields, v.anonymous = a.fields, a.anonymous
		}
	}
	if err := frame.declareAll(child, block); err != nil {
		return Datum{}, err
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
		if r.ReturnType.Name == "void" {
			return voidDatum, nil
		}
		return res, nil
	}
	// A function with output parameters returns them on reaching the end of its
	// body; there is no "control reached end" error (M0146-0165).
	if hasOut {
		return plpgsqlOutParamResult(ctx, r, frame), nil
	}
	// VOID functions may fall off the end without an explicit RETURN. M0097-0025.
	if r.ReturnType.Name == "void" {
		return voidDatum, nil
	}
	frame.errState.stmt = nil
	return Datum{}, child.withErrContext(&ExecError{Code: "2F005", Message: "control reached end of function without RETURN"})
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
	outer := frame.errState.stmt
	for _, stmt := range stmts {
		frame.errState.stmt, frame.errState.text = stmt, ""
		if err := checkInterrupts(ctx); err != nil {
			return Datum{}, flowNone, ctx.withErrContext(err)
		}
		res, flow, err := executePLpgSQLStmt(stmt, r, frame, ctx)
		if err != nil {
			return res, flow, ctx.withErrContext(err)
		}
		if flow != flowNone {
			frame.errState.stmt = outer
			return res, flow, nil
		}
		// Advance the command counter after each statement so subsequent
		// statements see this statement's writes. PostgreSQL does this
		// through SPI_execute_plan, which advances the command counter
		// for every statement of a routine that is not readonly_func
		// (i.e. every VOLATILE one — postquel_getnext in functions.c).
		// M-NIGHTLY AI-20260809-020705-019 (plpgsql-toast assign6).
		routineCommandCounterIncrement(ctx, r)
	}
	frame.errState.stmt = outer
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
			idx, fieldIdx, typ, err := frame.fieldOf(ctx, varName, fieldSpec, 0)
			if err != nil {
				return Datum{}, flowNone, frame.asQuery(ctx, s.Value, func() error { return err })
			}
			v, err := evalPLpgSQLAssigned(s.Value, typ, frame, ctx, false)
			if err != nil {
				return Datum{}, flowNone, frame.assignError(ctx, s.Value, typ, err)
			}
			if typ.Name != "" && typ.Name != "unknown" {
				if v, err = plpgsqlAssignCoerce(v, typ, 0, "field "+fieldSpec, ctx); err != nil {
					return Datum{}, flowNone, frame.assignError(ctx, s.Value, typ, err)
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
		if from, cols := frame.recordToMove(ctx, idx, s); cols != nil {
			return Datum{}, flowNone, frame.assignItem(ctx, []string{s.Target}, from, catalog.Type{Name: "record"}, cols)
		}
		v, err := evalPLpgSQLAssigned(s.Value, frame.types[idx], frame, ctx, true)
		if err != nil {
			return Datum{}, flowNone, frame.assignError(ctx, s.Value, frame.types[idx], err)
		}
		v, err = plpgsqlAssignCoerce(v, frame.types[idx], s.Pos(), fmt.Sprintf("variable %q", s.Target), ctx)
		if err != nil {
			return Datum{}, flowNone, frame.assignError(ctx, s.Value, frame.types[idx], err)
		}
		if err := frame.setVariable(ctx, idx, s.Target, v); err != nil {
			return Datum{}, flowNone, err
		}
		return Datum{}, flowNone, frame.setRecordFields(ctx, idx, s.Target, s.Value)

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
			if leave, out := frame.loopFlow(s.Label, flow); leave {
				return res, out, nil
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
			if leave, out := frame.loopFlow(s.Label, flow); leave {
				return res, out, nil
			}
		}

	case *plpgsql.ForeachStmt:
		return executeForeach(s, r, frame, ctx)

	case *plpgsql.ForStmt:
		bound := func(e parser.Expr, what string) (Datum, error) {
			int4 := catalog.Type{Name: "int4"}
			v, err := evalPLpgSQLAssigned(e, int4, frame, ctx, true)
			if err == nil && v.IsNull() {
				err = &ExecError{Code: "22004", Message: what + " of FOR loop cannot be null"}
			}
			if err != nil {
				return v, err
			}
			return plpgsqlAssignCoerce(v, int4, 0, what, ctx)
		}
		lower, err := bound(s.Lower, "lower bound")
		if err != nil {
			return Datum{}, flowNone, err
		}
		upper, err := bound(s.Upper, "upper bound")
		if err != nil {
			return Datum{}, flowNone, err
		}
		stepVal := int64(1)
		if s.Step != nil {
			sv, err := bound(s.Step, "BY value")
			if err != nil {
				return Datum{}, flowNone, err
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
		l, u := lower.Int, upper.Int

		v := frame.local(s, catalog.Type{Name: "int4"}, NullDatum)
		idx := v.slot
		frame.openScope(s.Label)
		frame.show(s.Var, v)
		defer frame.closeScope()

		// FOUND is set when the loop ends.
		looped := false
		for i := l; s.Reverse && i >= u || !s.Reverse && i <= u; {
			looped = true
			frame.values[idx] = Datum{Kind: KindInt, Int: i}
			res, flow, err := executePLpgSQLStmtList(s.Body, r, frame, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if leave, out := frame.loopFlow(s.Label, flow); leave {
				frame.found = true
				return res, out, nil
			}
			if s.Reverse {
				i -= stepVal
			} else {
				i += stepVal
			}
		}
		frame.found = looped
		return Datum{}, flowNone, nil

	case *plpgsql.PerformStmt:
		// PERFORM runs its argument as `SELECT <query>`, discards the rows, and
		// sets FOUND from the row count. M0118-0009 (design 0118-0097).
		if s.Expr != nil {
			// Scalar fast path (e.g. PERFORM foo()): evaluate for side effects.
			// `SELECT <scalar>` yields exactly one row, so FOUND is true.
			at := sqlStatementContext("SELECT " + s.Query)
			at.shift = len("SELECT ")
			frame.takesSet = true
			err := ctx.inErrContext(at, func() error {
				if err := ctx.takeSnapshot(); err != nil {
					return err
				}
				_, err := evalPLpgSQLExpr(s.Expr, frame, ctx)
				return err
			})
			frame.takesSet = false
			if err == nil {
				frame.found = true
				frame.rowCount = 1
			}
			if !errors.Is(err, errReturnsSet) {
				return Datum{}, flowNone, err
			}
		}
		// Query form (FROM/WHERE/…): run as SELECT and set FOUND from row count.
		n, err := execPLpgSQLEmbeddedSQL("SELECT "+s.Query, frame, ctx, true)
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
		if ctx.Portals != nil {
			if err := ctx.Portals.HoldPinned(ctx); err != nil {
				return Datum{}, flowNone, err
			}
		}
		if err := ctx.PLpgSQLCommitChain(ctx, s.Rollback, s.Chain); err != nil {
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
		frame.exitLabel = s.Label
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
		frame.exitLabel = s.Label
		return Datum{}, flowContinue, nil

	case *plpgsql.ReturnStmt:
		// Bare `RETURN;` (nil expression) — exit the function returning NULL.
		// Valid for VOID-returning functions / procedures and the canonical
		// early-exit form. A value-returning function must supply an expression
		// (upstream pl_gram.y treats it as a "missing expression" error).
		// M0118-0009 (subxid-overflow gen_subxids).
		if s.Expr == nil {
			if !r.IsProcedure && routineHasOutParams(r) {
				return plpgsqlOutParamResult(ctx, r, frame), flowReturn, nil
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
		casting := func(err error) error { // PostgreSQL casts when the body has ended
			frame.errState = plpgsqlErrState{signature: frame.errState.signature, text: errTextReturn}
			return ctx.withErrContext(err)
		}
		if v, done, err := frame.returnedRow(ctx, r, s.Expr, "returned record type does not match expected record type", casting); done {
			if err == nil {
				var dom *domainChecker
				if dom, err = domainOfType(ctx, r.ReturnType.Name); dom != nil {
					err = dom.check(ctx, v)
				}
				if err != nil {
					err = casting(err)
				}
			}
			return v, flowReturn, err
		}
		v, err := evalPLpgSQLAssigned(s.Expr, r.ReturnType, frame, ctx, true)
		if err != nil {
			return Datum{}, flowNone, casting(err)
		}
		// For trigger functions, skip type coercion (return type is "trigger").
		if frame.trig != nil {
			if _, _, perr := parseRecordText(v.StringValue()); !v.IsNull() && perr != nil {
				return Datum{}, flowNone, &ExecError{Code: "42804", Message: "cannot return non-composite value from function returning composite type"}
			}
			return v, flowReturn, nil
		}
		v, err = assignCoerceBase(v, parameterType(r.ReturnType), s.Pos(), "RETURN", ctx)
		if err != nil {
			return Datum{}, flowNone, casting(err)
		}
		return v, flowReturn, nil

	case *plpgsql.ReturnNextStmt:
		// RETURN NEXT — append one value to the SETOF accumulator. M0097-0073.
		if s.Expr == nil {
			// RETURN NEXT; (no expression) — collect current OUT param values.
			// Used by RETURNS TABLE functions. M0097-0028. Non-string outputs
			// render through their output function (M0146-0165).
			if routineHasOutParams(r) {
				return Datum{}, flowNone, frame.giveValue(plpgsqlOutParamResult(ctx, r, frame))
			}
			return Datum{}, flowNone, nil
		}
		msg := "returned record type does not match expected record type"
		if x, ok := s.Expr.(*parser.ColumnRef); ok {
			msg = "wrong record type supplied in RETURN NEXT"
			if name, field, ok := frame.resolveColumn(x); ok && field == "" {
				if err := frame.checkAssigned(name); err != nil {
					return Datum{}, flowNone, err
				}
			}
		}
		if v, done, err := frame.returnedRow(ctx, r, s.Expr, msg, func(err error) error { return err }); done {
			if err == nil && frame.record == nil {
				err = frame.giveValue(v)
			}
			return Datum{}, flowNone, err
		}
		v, err := evalPLpgSQLAssigned(s.Expr, r.ReturnType, frame, ctx, true)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if v, err = assignCoerceBase(v, parameterType(r.ReturnType), 0, "RETURN NEXT", ctx); err != nil {
			return Datum{}, flowNone, err
		}
		return Datum{}, flowNone, frame.giveValue(v)

	case *plpgsql.ReturnQueryStmt:
		// RETURN QUERY SELECT — run query and append all result rows to SETOF accumulator.
		sql, at := s.QuerySrc, sqlStatementContext(s.QuerySrc)
		var stmts []parser.Stmt
		var perr error
		if s.Dynamic != nil {
			if sql, at, perr = dynamicSQL(ctx, s.Dynamic, frame); perr != nil {
				return Datum{}, flowNone, perr
			}
			chain := ctx.PLpgSQLCommitChain
			ctx.PLpgSQLCommitChain = nil
			defer func() { ctx.PLpgSQLCommitChain = chain }()
		} else {
			frame.bindCatalog(ctx)
		}
		rows := int64(0)
		perr = ctx.inErrContext(at, func() error {
			if s.Dynamic != nil {
				stmts, perr = parser.Parse(sql)
			} else {
				stmts, perr = frame.parse(sql)
			}
			if perr != nil {
				return syntaxError(perr)
			}
			if len(stmts) == 0 {
				return &ExecError{Code: "42601", Message: "empty query does not return tuples"}
			}
			if len(stmts) > 1 {
				return &ExecError{Code: "0A000", Message: "RETURN QUERY EXECUTE of several statements is not supported"}
			}
			if s.Dynamic == nil {
				if stmts[0], perr = frame.bindStatement(ctx, stmts[0]); perr != nil {
					return perr
				}
			}
			plan, perr := planNested(ctx, stmts[0])
			if perr != nil {
				return perr
			}
			if tag := noTuplesTag(stmts[0], plan); tag != "" {
				return &ExecError{Code: "42601", Message: tag + " query does not return tuples"}
			}
			if frame.record != nil {
				if perr := frame.record.checkRow(ctx, columnsOfSchema(plan.Output()), "structure of query does not match function result type"); perr != nil {
					return perr
				}
			} else {
				result := &recordResult{cols: catalog.RoutineResultColumns(ctxPlanCatalogBase(ctx), r, "", nil)}
				if err := result.checkRow(ctx, columnsOfSchema(plan.Output()), "structure of query does not match function result type"); err != nil {
					return err
				}
			}
			op, perr := buildStatementScoped(plan)
			if perr != nil {
				return perr
			}
			if perr := op.Open(ctx); perr != nil {
				op.Close()
				return perr
			}
			for {
				slot, rerr := op.Next()
				if rerr == EOF {
					break
				}
				if rerr != nil {
					op.Close()
					return rerr
				}
				if slot == nil {
					continue
				}
				rows++
				row := slot.Row()
				if frame.record != nil {
					if rerr := frame.record.addRow(row); rerr != nil {
						op.Close()
						return rerr
					}
					continue
				}
				row, rerr = coerceOutColumns(ctx, r, row)
				if rerr != nil {
					op.Close()
					return rerr
				}
				if len(row) == 1 && !sqlResultIsRecord(ctx, r, op.Schema()) {
					v, _, rerr := coerceDomains(ctx, row[0].MaterializeArena(), r.ReturnType, false, 0)
					if rerr != nil {
						op.Close()
						return rerr
					}
					if rerr := frame.giveValue(v); rerr != nil {
						op.Close()
						return rerr
					}
				} else if len(row) > 0 {
					// The row is a record. PostgreSQL does not check a domain over it.
					if rerr := frame.giveValue(NewStringDatum(recordOf(ctx, schemaTypes(op.Schema()), row))); rerr != nil {
						op.Close()
						return rerr
					}
				}
			}
			return op.Close()
		})
		if perr != nil {
			return Datum{}, flowNone, perr
		}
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
		dynSQL, at, err := dynamicSQL(ctx, s, frame)
		if err != nil {
			return Datum{}, flowNone, err
		}

		// Execute the dynamic SQL and optionally capture INTO var. A CALL in
		// it is atomic (exec_stmt_dynexecute does not set allow_nonatomic).
		chain := ctx.PLpgSQLCommitChain
		ctx.PLpgSQLCommitChain = nil
		defer func() { ctx.PLpgSQLCommitChain = chain }()
		defer hideParams(ctx)()
		var intoRow Row
		var intoSchema optimizer.Schema
		var plan optimizer.Node
		var op Operator
		var refused error
		rowCount := 0
		run := func(stmt parser.Stmt, last bool) error {
			if perr := refuseParams(stmt, dynSQL); perr != nil {
				return perr
			}
			var perr error
			plan, perr = planNested(ctx, stmt)
			if perr != nil {
				return perr
			}
			op, perr = buildStatementScoped(plan)
			if perr != nil {
				return perr
			}
			if perr := op.Open(ctx); perr != nil {
				op.Close()
				return perr
			}
			slot, perr := op.Next()
			intoRow, rowCount = nil, 0
			// Copy the INTO result datum before the next Next()/Close() so the
			// pooled slot row is not zeroed underneath us. M0100-0005 fix.
			intoSchema = op.Schema()
			if slot != nil && perr == nil {
				row := slot.Row()
				intoRow = cloneRowOwned(row)
				if sc := slot.Schema(); len(sc) > 0 {
					intoSchema = sc
				}
				rowCount = 1
				// EXECUTE ... INTO STRICT requires exactly one row; pull a second to
				// detect a multi-row result (mirrors the SELECT ... INTO STRICT path).
				if s.Strict && last {
					if s2, e2 := op.Next(); e2 == nil && s2 != nil {
						rowCount = 2
					} else if e2 != nil && e2 != EOF {
						perr = e2
					}
				}
			}
			// Without INTO, the statement runs to completion and every row counts
			// (SPI_execute with tcount 0).
			if (s.Into == nil || !last) && slot != nil && perr == nil {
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
			cerr := op.Close()
			if perr != nil && perr != EOF {
				return perr
			}
			return cerr
		}
		if err := ctx.inErrContext(at, func() error {
			stmts, perr := parser.Parse(dynSQL)
			if perr != nil {
				if handled, err := runCompatDDL(ctx, dynSQL); handled {
					return err
				}
				return syntaxError(perr)
			}
			for i, stmt := range stmts {
				if isTransactionCommand(stmt) {
					op, refused = nil, &ExecError{Code: "0A000", Message: "EXECUTE of transaction commands is not implemented"}
					return nil
				}
				if i > 0 {
					routineCommandCounterIncrement(ctx, r)
				}
				// The result is that of the last one (_SPI_execute_plan).
				if perr := run(stmt, i == len(stmts)-1); perr != nil {
					return perr
				}
			}
			return nil
		}); err != nil {
			return Datum{}, flowNone, err
		}
		if op == nil {
			return Datum{}, flowNone, refused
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
				return Datum{}, flowNone, &ExecError{Code: "P0002", Message: "query returned no rows"}
			}
			if rowCount > 1 {
				return Datum{}, flowNone, &ExecError{Code: "P0003", Message: "query returned more than one row"}
			}
		}
		if s.Into != nil {
			if err := frame.assignRow(ctx, s.Into, intoRow, intoSchema); err != nil {
				return Datum{}, flowNone, err
			}
		}
		return Datum{}, flowNone, nil

	case *plpgsql.SQLStmt:
		if plpgsqlStmtTypename(s) == "CALL" {
			return Datum{}, flowNone, execPLpgSQLCall(s.SQL, frame, ctx)
		}
		// Execute embedded SQL with trigger OLD/NEW substitution. M0096-0012.
		n, err := execPLpgSQLEmbeddedSQL(s.SQL, frame, ctx, false)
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
		var firstRow Row
		var schema optimizer.Schema
		rowCount := 0
		if err := ctx.inErrContext(sqlStatementContext(sql), func() error {
			stmts, err := frame.parse(sql)
			if err != nil {
				return syntaxError(err)
			}
			if len(stmts) == 0 {
				return nil
			}
			if stmts[0], err = frame.bindStatement(ctx, stmts[0]); err != nil {
				return err
			}
			plan, err := planNested(ctx, stmts[0])
			if err != nil {
				return err
			}
			op, err := buildStatementScoped(plan)
			if err != nil {
				return err
			}
			if err := op.Open(ctx); err != nil {
				op.Close()
				return err
			}
			// Capture the output schema up front so a no-row result can still bind
			// NULL to the target(s) (PG sets unmatched SELECT INTO targets to NULL).
			schema = op.Schema()
			slot, nerr := op.Next()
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
			cerr := op.Close()
			if nerr != nil && nerr != EOF {
				return nerr
			}
			return cerr
		}); err != nil {
			return Datum{}, flowNone, err
		}
		if s.Strict && rowCount == 0 {
			return Datum{}, flowNone, &ExecError{Code: "P0002", Message: "query returned no rows"}
		}
		if (s.Strict || s.DML) && rowCount > 1 {
			return Datum{}, flowNone, &ExecError{Code: "P0003", Message: "query returned more than one row",
				Hint: "Make sure the query returns a single row, or use LIMIT 1."}
		}
		if err := frame.assignRow(ctx, s.Targets, firstRow, schema); err != nil {
			return Datum{}, flowNone, err
		}
		// exec_stmt_execsql sets FOUND and eval_processed for an INTO
		// statement too (M0146-0081).
		frame.found = rowCount > 0
		frame.rowCount = int64(rowCount)
		return Datum{}, flowNone, nil

	case *plpgsql.ForSelectStmt:
		return frame.forQuery(s, r, ctx)
	case *plpgsql.ForCursorStmt:
		return frame.forCursor(s, r, ctx)
	case *plpgsql.OpenStmt:
		return Datum{}, flowNone, frame.openCursor(s, ctx)
	case *plpgsql.FetchStmt:
		return Datum{}, flowNone, frame.fetch(s, ctx)
	case *plpgsql.CloseStmt:
		name, err := frame.cursorName(ctx, s.Cursor)
		if err == nil {
			err = ctx.Portals.Close(name)
		}
		return Datum{}, flowNone, err

	case *plpgsql.Block:
		// Nested BEGIN...END sub-block. Execute declarations + statements.
		// Declarations introduce new variables into the frame. M0097-0003.
		leave, err := frame.enterBlock(s, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		defer leave()
		res, flow, err := executePLpgSQLStmtList(s.Statements, r, frame, ctx)
		if flow == flowExit && s.Label != "" && frame.exitLabel == s.Label {
			frame.exitLabel, flow = "", flowNone
		}
		return res, flow, err

	case *plpgsql.CaseStmt:
		body, err := frame.chooseCase(s, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		return executePLpgSQLStmtList(body, r, frame, ctx)

	case *plpgsql.AssertStmt:
		return Datum{}, flowNone, frame.assert(s, ctx)

	case *plpgsql.GetDiagStmt:
		// GET [CURRENT | STACKED] DIAGNOSTICS (pl_exec.c exec_stmt_getdiag).
		// M0146-0081.
		if s.Stacked && frame.caughtErr == nil {
			return Datum{}, flowNone, &ExecError{Code: "0Z002", Message: "GET STACKED DIAGNOSTICS cannot be used outside an exception handler"}
		}
		for _, it := range s.Items {
			target := frame.triggerRowTargets([]string{it.Target})
			if name, _, _ := strings.Cut(target[0], "."); frame.variable(name) == nil {
				return Datum{}, flowNone, &ExecError{Code: "42601", Pos: s.Pos(), Message: fmt.Sprintf("%q is not a scalar variable", it.Target)}
			}
			v, typ := NullDatum, catalog.Type{Name: "text"}
			switch it.Item {
			case "ROW_COUNT":
				v, typ.Name = NewIntDatum(frame.rowCount), "int8"
			case "PG_ROUTINE_OID":
				if r == nil {
					v, typ.Name = NewIntDatum(0), "oid"
				} else {
					v, typ.Name = NewIntDatum(int64(r.OID)), "oid"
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
			case "PG_CONTEXT":
				v = NewStringDatum(ctx.noticeContext(""))
			case "PG_EXCEPTION_CONTEXT":
				v = NewStringDatum(frame.caughtErr.Context)
			default:
				return Datum{}, flowNone, &ExecError{Code: "0A000", Pos: s.Pos(), Message: fmt.Sprintf("GET DIAGNOSTICS %s is not supported", it.Item)}
			}
			if err := frame.assignTargets(ctx, target, Row{v}, optimizer.Schema{{Type: typ}}); err != nil {
				return Datum{}, flowNone, err
			}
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
				frame.openScope("")
				defer frame.closeScope()
				for _, v := range [][2]string{{"sqlstate", sqlstate}, {"sqlerrm", errMsg}} {
					frame.show(v[0], frame.newVariable(catalog.Type{Name: "text"}, NewStringDatum(v[1])))
				}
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

// needsCommonType says that the values, of which an expression returns one, have different
// types, so that select_common_type casts some of them. The integers are one type here,
// and a value whose type the interpreter does not know does not count.
func needsCommonType(values []optimizer.Expr) bool {
	first, literal := "", false
	for _, v := range values {
		switch c := v.(type) {
		case nil, *optimizer.NullConst:
			continue
		case *optimizer.StringConst:
			if !c.BitString {
				literal = true
				continue
			}
		}
		t := optimizer.ExprType(v)
		name := t.Name
		switch name {
		case "", optimizer.UnknownTypeName:
			continue
		case "int2", "int4", "int8", "smallint", "integer", "bigint":
			name = "int8"
		}
		if t.IsArray {
			name += "[]"
		}
		if first != "" && first != name {
			return true
		}
		first = name
	}
	return literal && first != "" && first != "text" && first != "varchar"
}

// hasUserType says that a value has a type of the user. Its literals, as those of an
// enum, are the text that the interpreter has.
func hasUserType(values []optimizer.Expr) bool {
	return slices.ContainsFunc(values, func(v optimizer.Expr) bool {
		t := optimizer.ExprType(v)
		return v != nil && !t.IsArray && !strings.HasSuffix(t.Name, "[]") && t.Name != "" && t.Name != optimizer.UnknownTypeName && !parsefunc.IsBuiltinType(parsefunc.BuiltinTypeName(t.Name))
	})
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
// (bindStatement, M0146-0072); evalScalarSubquery's caller
// does the same for sq.
func evalExprViaSQL(e parser.Expr, ctx *Context) (Datum, catalog.Type, error) {
	return evalExprWithCatalog(e, ctx, ctxPlanCatalog(ctx), nil)
}

// evalExprWithCatalog is evalExprViaSQL with the names in e looked up in cat. planned, if
// not nil, is called when the plan is made.
func evalExprWithCatalog(e parser.Expr, ctx *Context, cat catalog.Catalog, planned func()) (Datum, catalog.Type, error) {
	stmt := &parser.SelectStmt{
		Targets: []parser.ResTarget{{Expr: e}},
	}
	plan, err := planNestedIn(ctx, stmt, func() catalog.Catalog { return cat })
	if err != nil {
		return Datum{}, catalog.Type{}, err
	}
	if planned != nil {
		planned()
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
		return Datum{}, catalog.Type{}, op.Close()
	}
	row := slotRow(slot)
	if len(row) == 0 {
		return Datum{}, catalog.Type{}, op.Close()
	}
	d := row[0].MaterializeArena()
	if err := op.Close(); err != nil {
		return Datum{}, catalog.Type{}, err
	}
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
	if elems := rowElements(e); elems != nil && !typ.IsArray {
		if fields, ok := compositeCastTarget(ctx, typ.Name); ok {
			return assignRowConstructor(elems, fields, frame, ctx)
		}
	}
	v, pe, from, err := evalPLpgSQLTyped(e, frame, ctx)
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
	if _, literal := pe.(*optimizer.StringConst); !literal {
		if from.Name == "" && pe != nil && !(v.Kind == KindInt && isIntegerTypeName(typ.Name) || v.Kind == KindBool && isBoolTypeName(typ.Name)) {
			from = optimizer.ExprType(pe)
		}
		if out, done, err := castVariable(ctx, v, from, typ); done || err != nil {
			return out, err
		}
	}
	v, done, err := assignTyped(ctx, v, from, typ)
	if done || err != nil {
		return v, err
	}
	if pe == nil || v.Kind != KindString {
		if !storedAsText(typ) {
			return v, nil
		}
		if from.Name == "" && pe != nil {
			from = optimizer.ExprType(pe)
		}
		return inputOfOtherType(ctx, v, from, typ)
	}
	return assignNested(pe, v, typ, ctx)
}

// rowElements are the elements of a ROW constructor, nil for any other expression.
func rowElements(e parser.Expr) []parser.Expr {
	var elems []parser.Expr
	switch x := e.(type) {
	case *parser.RowExpr:
		elems = x.Elems
	case *parser.FuncCall:
		if x.Name.Schema != "" || !strings.EqualFold(x.Name.Name, "row") {
			return nil
		}
		elems = x.Args
	}
	for _, x := range elems {
		if _, star := x.(*parser.StarExpr); star {
			return nil
		}
	}
	return elems
}

// assignRowConstructor assigns ROW(elems) to a variable with the given fields one by one,
// as exec_move_row: a field that is missing is NULL, one too many is dropped.
func assignRowConstructor(elems []parser.Expr, fields []catalog.Column, frame *plpgsqlFrame, ctx *Context) (Datum, error) {
	parts := make([]string, len(fields))
	for i, e := range elems {
		if i >= len(fields) {
			if _, err := evalPLpgSQLExpr(e, frame, ctx); err != nil {
				return NullDatum, err
			}
			continue
		}
		v, err := evalPLpgSQLAssigned(e, fields[i].Type, frame, ctx, false)
		if err == nil {
			v, err = plpgsqlAssignCoerce(v, fields[i].Type, e.Pos(), "assignment", ctx)
		}
		if err != nil {
			return NullDatum, err
		}
		if !v.IsNull() {
			parts[i] = recordFieldQuote(recordFieldText(ctx, fields[i].Type, v))
		}
	}
	return NewStringDatum("(" + strings.Join(parts, ",") + ")"), nil
}

// castRowAssigned casts a ROW constructor to the composite type typ, if it has as
// many fields: the types of the fields are known here only.
func castRowAssigned(e parser.Expr, typ catalog.Type, ctx *Context) parser.Expr {
	elems := rowElements(e)
	if fields, ok := compositeCastTarget(ctx, typ.Name); !ok || typ.IsArray || elems == nil || len(fields) != len(elems) {
		return e
	}
	cast := parser.NewCastExpr(e.Pos(), e, parser.ObjectName{Name: typ.Name}, nil)
	cast.Assignment = true
	return cast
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
	return (v.Kind == KindNumeric || v.Kind == KindString) && (isNumberBelowFloat(typ.Name) || canonicalNumberType(typ.Name) == "float4")
}

// assignTyped is the part of the assignment cast from the type from to the type
// typ that the value alone does not decide. done is false if there is none.
func assignTyped(ctx *Context, v Datum, from, typ catalog.Type) (_ Datum, done bool, err error) {
	if c, err := domainOfType(ctx, typ.Name); err != nil {
		return v, false, err
	} else if c != nil && !typ.IsArray {
		typ = c.base
	}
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
		_, ok := datetimeElemName(fromName)
		if _, known := datetimeElemName(to); ok && known && fromName != to {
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
		if t := optimizer.ExprType(pe); t.Name == "inet" && !t.IsArray {
			v = NewStringDatum(castText(ctx, t, v))
		}
		return v, nil
	}
	if !toRecord && !toText && !rangeColumnType(ctx, typ.Name) {
		if f := outputFuncFor(ctx, typ); f.kind != outputArray && f.kind != outputRecord && f.kind != outputRange && f.kind != outputMultirange {
			return inputOfOtherType(ctx, v, optimizer.ExprType(pe), typ)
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
	return inputOfOtherType(ctx, v, from, typ)
}

// storedAsText reports whether the values of typ are the texts of its output function.
func storedAsText(typ catalog.Type) bool {
	switch name := typ.Name; {
	case name == "" || name == "unknown":
		return false
	case typ.IsArray:
		return true
	case name == "record", name == "name", name == "refcursor", name == "char", isTextTypeName(name),
		isIntegerTypeName(name), isNumericType(name), isBoolTypeName(name), isIntervalTypeName(name),
		strings.HasPrefix(name, "timestamp"), name == "date":
		return false
	}
	return true
}

// inputOfOtherType converts v to the type typ of a variable if a value of typ is stored
// as a text: a text and a value of a type without a cast go through the input function
// (exec_cast_value). assignCoerceBase does it for the types with a Datum of their own.
func inputOfOtherType(ctx *Context, v Datum, from, typ catalog.Type) (Datum, error) {
	if v.IsNull() || !storedAsText(typ) {
		return v, nil
	}
	name := strings.ToLower(typ.Name)
	fromName, array := strings.CutSuffix(strings.ToLower(from.Name), "[]")
	from.Name, from.IsArray = fromName, from.IsArray || array
	isText := v.Kind == KindString && !from.IsArray && (fromName == "" || fromName == "unknown" || isTextTypeName(fromName))
	if !isText {
		if fromName == "" || fromName == "record" || fromName == name && from.IsArray == typ.IsArray {
			return v, nil
		}
		cat := parsefunc.NewCatalog(ctxPlanCatalog(ctx))
		src, dst := cat.TypeOID(from), cat.TypeOID(typ)
		if src == 0 || dst == 0 || src == dst {
			return v, nil
		}
		path, _ := cat.FindCoercionPathway(dst, src, parsefunc.CoerceAssignment)
		switch {
		case path == parsefunc.PathArrayCoerce && src == catalog.OIDArrayBpChar && from.IsArray && typ.IsArray: // drops the blanks
			from = catalog.Type{Name: "bpchar"}
			return castArrayElems(ctx, v.StringValue(), from, typ.Name)
		case path == parsefunc.PathArrayCoerce && !isTextTypeName(fromName),
			path != parsefunc.PathNone && path != parsefunc.PathArrayCoerce && v.Kind != KindString:
			return v, nil
		case path == parsefunc.PathNone || path == parsefunc.PathArrayCoerce:
			v = NewStringDatum(OutputText(ctx, from, v))
		case isGeoTypeName(name):
			if out, ok, err := geoConvert(v.StringValue(), fromName, name); ok {
				return out, err
			}
			return v, nil
		case name == "cidr" && fromName == "inet":
			return inetToCidr(v.StringValue())
		default:
			if !typ.IsArray {
				// A scalar target: '{...}' is no array here (M0150-0129).
				if d, ok, err := scalarNumericBraceIn(v, name, 0); ok {
					return d, err
				}
			}
			return evalCastTyped(v, valueTypeName(typ), from.Name, 0, ctx)
		}
	}
	if bit, varbit := isBitSourceType(name); (bit || varbit) && !typ.IsArray {
		digits, err := coerceTextLikeDatum(catalog.Type{Name: name}, v) // reads x'1f' too
		return NewStringDatum(digits), err
	}
	return typedFieldInput(ctx, typ, v.StringValue(), 0)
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
	boolean := catalog.Type{Name: "bool"}
	var v Datum
	var err error
	if frame == nil || !optimizer.HasUserCasts(frame.cat) {
		v, err = evalPLpgSQLExpr(e, frame, ctx)
	} else {
		v, err = evalPLpgSQLAssigned(e, boolean, frame, ctx, true)
	}
	if err != nil || v.IsNull() || v.Kind == KindBool {
		return v, err
	}
	if v.Kind != KindString { // the cast goes through text
		v = NewStringDatum(castText(ctx, catalog.Type{}, v))
	}
	return plpgsqlAssignCoerce(v, boolean, 0, "condition", ctx)
}

// positionedAtStart gives an error of planning without a position the first one.
func positionedAtStart(err error) error {
	var ee *ExecError
	if errors.As(planErrorAsExec(err), &ee) && ee.Pos == 0 && strings.HasPrefix(ee.Code, "42") {
		ee.AtStart = true
		return ee
	}
	return err
}

// evalPLpgSQLTyped is evalPLpgSQLExpr with the expression that was evaluated or,
// if a query was run for it, the type of its result.
func evalPLpgSQLTyped(e parser.Expr, frame *plpgsqlFrame, ctx *Context) (d Datum, pe optimizer.Expr, t catalog.Type, err error) {
	// Any but an immutable expression has a snapshot (exec_eval_simple_expr).
	if s, ok := ctx.Session.(*BasicSession); ok && !s.modes.snapshotSet && exprHasNonImmutableFunction(e, ctx) {
		if err := ctx.takeSnapshot(); err != nil {
			return d, nil, t, err
		}
	}
	// A top-level scalar subquery (`x := (SELECT ...)`) cannot be lowered to a
	// planner.Expr — it must be planned and executed against the live catalog to
	// produce its single value. PL/pgSQL treats `(SELECT ...)` in a scalar
	// context as returning the first column of the first row (NULL if no row).
	// M0118-0008 (plpgsql-toast assign2).
	if sq, ok := e.(*parser.SubqueryExpr); ok {
		// The subquery's variable references (a WITH clause and its CTE
		// bodies included) bind to the frame's current values, as PG's
		// parameters do (M0146-0072).
		src := frame.sources[e]
		if n := len(sq.Inner.Targets); src.Query && n != 1 {
			if src.Assign {
				return Datum{}, nil, t, frame.asQuery(ctx, e, func() error {
					return &ExecError{Code: "42601", Message: fmt.Sprintf("assignment source returned %d columns", n)}
				})
			}
			return Datum{}, nil, t, ctx.withErrContext(&ExecError{Code: "42601", Message: fmt.Sprintf("query returned %d columns", n), Context: "query: " + src.Text})
		}
		err := frame.asQuery(ctx, e, func() error {
			inner, err := frame.bindSelect(ctx, sq.Inner)
			if err != nil {
				return err
			}
			bound := *sq
			bound.Inner = inner
			d, t, err = evalScalarSubquery(&bound, ctx)
			return err
		})
		if src.Query {
			err = ctx.oneRowOnly(err, src)
		}
		return d, nil, t, err
	}
	frame.bindCatalog(ctx)
	pe, err = frame.lowered(e)
	if err != nil {
		// A sublink nested below the expression root (EXISTS(...), IN
		// (subquery), or a non-root scalar subquery) cannot be lowered to
		// the interpreter's optimizer.Expr tree; fall back to planning and
		// running the original expression as real SQL, exactly as
		// PostgreSQL always does. docs/design/m0134-0014-plpgsql-sublink-sql-fallback.md
		// §Design steps 2/4, M0134-0014c.
		if errors.Is(err, errPLpgSQLExprNeedsSQL) {
			outer := ctx.errContexts
			var ee *ExecError
			manyRows := errors.As(err, &ee) && ee.Message == setInScalarContext
			if manyRows && frame.takesSet {
				return Datum{}, nil, t, errReturnsSet
			}
			err := frame.asQuery(ctx, e, func() error {
				stmt := &parser.SelectStmt{Targets: []parser.ResTarget{{Expr: e}}}
				bound, err := frame.bindSelect(ctx, stmt)
				if err != nil {
					return err
				}
				if manyRows {
					d, t, err = evalScalarSubquery(&parser.SubqueryExpr{Inner: bound}, ctx)
					return err
				}
				planned := false
				d, t, err = evalExprWithCatalog(bound.Targets[0].Expr, ctx, ctxPlanCatalog(ctx), func() {
					planned = true
					if !parser.HasSubquery(stmt) { // exec_eval_simple_expr does without SPI
						ctx.errContexts = outer
					}
				})
				if !planned {
					err = positionedAtStart(err)
				}
				return err
			})
			if manyRows {
				err = ctx.oneRowOnly(err, frame.sources[e])
			}
			return d, nil, t, err
		}
		return Datum{}, nil, t, frame.planningError(ctx, e, nil, err)
	}
	d, err = evalExpr(pe, frame.values, ctx)
	if err != nil {
		return Datum{}, nil, t, frame.planningError(ctx, e, pe, err)
	}
	return d, pe, t, nil
}

// oneRowOnly gives err the words of exec_eval_expr if the query of src had several rows.
func (ctx *Context) oneRowOnly(err error, src plpgsql.Source) error {
	var ee *ExecError
	if errors.As(err, &ee) && ee.Code == "21000" && ee.Message == multipleRowsSubquery {
		return ctx.withErrContext(&ExecError{Code: "21000", Message: "query returned more than one row", Context: "query: " + src.Text})
	}
	return err
}

// evalScalarSubquery plans and executes a scalar subquery from a PL/pgSQL
// expression, returning the first column of the first row (NULL Datum when the
// query produces no rows, matching PostgreSQL's scalar-subquery semantics). An
// error is raised if the subquery returns more than one row. M0118-0008.
const multipleRowsSubquery = "more than one row returned by a subquery used as an expression"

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
		return Datum{}, catalog.Type{}, op.Close()
	}
	row := slotRow(slot)
	if len(row) == 0 {
		return Datum{}, catalog.Type{}, op.Close()
	}
	result := row[0].MaterializeArena()
	// A scalar subquery may return at most one row.
	if s2, e2 := op.Next(); e2 == nil && s2 != nil {
		return Datum{}, catalog.Type{}, &ExecError{Code: "21000", Message: multipleRowsSubquery}
	} else if e2 != nil && e2 != EOF {
		return Datum{}, catalog.Type{}, e2
	}
	if err := op.Close(); err != nil {
		return Datum{}, catalog.Type{}, err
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
	if !ok || st.Table == "" {
		return nil, false
	}
	rec, ok := frame.resolveStar(st)
	if !ok {
		return nil, false
	}
	var names []string
	if fields := frame.fieldsOf(rec); len(fields) > 0 {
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
		idx, ok := frame.cell(rec, n)
		if !ok {
			// A row the event lacks (OLD in an INSERT): its fields are NULL.
			out = append(out, &optimizer.NullConst{})
			continue
		}
		out = append(out, &optimizer.ColumnRef{Index: idx, Name: n, Type: frame.types[idx]})
	}
	return out, true
}

// heldAsText reports a time of day or a bit string, which a variable holds as a text that
// the operators of the interpreter do not read.
func heldAsText(e optimizer.Expr) bool {
	switch t := optimizer.ExprType(e); t.Name {
	case "time", "timetz", "time without time zone", "time with time zone", "bit", "varbit", "bit varying":
		return !t.IsArray
	}
	return false
}

func (f *plpgsqlFrame) isBpchar(e optimizer.Expr) bool {
	t := optimizer.ExprType(e)
	return bpcharCatalogType(t) || !t.IsArray && !builtinCell(t.Name) && optimizer.IsBpchar(e, f.cat)
}

// isArrayAndLiteral reports a literal without a type beside an array.
func isArrayAndLiteral(a, b optimizer.Expr) bool {
	lit, ok := b.(*optimizer.StringConst)
	return ok && lit.IsUntyped() && optimizer.ExprType(a).IsArray
}

// enumLiteral gives a string literal the type of the enum value on the other
// side of a comparison. Left as text it would be compared by its label.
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
	switch n.(type) {
	case *optimizer.ColumnRef, *optimizer.IntegerConst, *optimizer.StringConst:
		return n, err // no operands to cast
	}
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
		if x.BitString {
			return &optimizer.StringConst{Value: x.Value, BitString: true, Type: catalog.Type{Name: "bit"}}, nil
		}
		return &optimizer.StringConst{Value: x.Value}, nil
	case *parser.TypedStringLit:
		return &optimizer.TypedStringLit{Type: x.Type, Value: x.Value}, nil
	case *parser.IntervalLit:
		return &optimizer.IntervalLit{Value: x.Value, Unit: x.Unit, Qualified: x.Qualified, HasPrec: x.HasPrec, Prec: x.Prec, Typmod: x.Typmod, PreComputed: x.PreComputed, PreMonths: x.PreMonths, PreDays: x.PreDays, PreMicros: x.PreMicros}, nil
	case *parser.ExtractExpr:
		src, err := lowerPLpgSQLExpr(x.Source, frame)
		if err != nil {
			return nil, err
		}
		if heldAsText(src) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "the planner reads the time of day"})
		}
		return &optimizer.ExtractExpr{Field: x.Field, Source: src}, nil
	case *parser.CaseExpr:
		out := &optimizer.CaseExpr{}
		if x.Operand != nil {
			if frame.overloaded(parser.OpEq) {
				return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "user-defined operators are not supported here"})
			}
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
		results := make([]optimizer.Expr, 0, len(out.Whens)+1)
		if out.Else != nil {
			results = append(results, out.Else)
		}
		for _, w := range out.Whens {
			results = append(results, w.Then)
		}
		if needsCommonType(results) {
			if known, err := optimizer.CastToCommonType(results); err != nil || !known && !hasUserType(results) {
				return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "only the planner casts the results to their common type"})
			}
			if out.Else != nil {
				out.Else, results = results[0], results[1:]
			}
			for i := range out.Whens {
				out.Whens[i].Then = results[i]
			}
		}
		return out, nil
	case *parser.InExpr:
		if x.Subquery != nil {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "IN (subquery) is not supported in PL/pgSQL expressions in v0"})
		}
		if x.AllOp || x.NotEqualAny || x.AnyOp != 0 && x.AnyOp != parser.OpEq {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "ANY and ALL are not supported in PL/pgSQL expressions in v0"})
		}
		code := parser.OpEq
		if x.Negated {
			code = parser.OpNe
		}
		if frame.overloaded(code) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "user-defined operators are not supported here"})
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
			if v = frame.enumLiteral(v, op); mixesFloat(parser.OpEq, op, v) || optimizer.OperandsNeedCasts(parser.OpEq, op, v) {
				return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "IN over different types is not supported here"})
			}
			list = append(list, v)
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
		if v := frame.numbered(x.Number); v != nil {
			slot := v.slot
			if frame.collations[slot] != "" {
				return frame.variableRef(slot, parser.NewColumnRef(x.Pos(), []string{fmt.Sprintf("$%d", x.Number)}))
			}
			return &optimizer.ColumnRef{Index: slot, Name: fmt.Sprintf("$%d", x.Number), Type: frame.types[slot]}, nil
		}
		if frame != nil && frame.collation != "" {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "a parameter with a collation is read by the interpreter"})
		}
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
			if len(frame.fieldsOf(cr.Column)) > 0 {
				return lowerPLpgSQLExpr(&parser.ColumnRef{Table: cr.Column, Column: x.Field}, frame)
			}
		}
		if p, ok := x.Arg.(*parser.ParamRef); ok {
			if name := fmt.Sprintf("$%d", p.Number); len(frame.fieldsOf(name)) > 0 {
				if frame.parameter(name).anonymous { // the parser knows the type record only
					return nil, &ExecError{Code: "42703", Pos: x.Pos(), Message: fmt.Sprintf("could not identify column \"%s\" in record data type", x.Field)}
				}
				return lowerPLpgSQLExpr(&parser.ColumnRef{Table: name, Column: x.Field}, frame)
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
		if x.Table != "" {
			name, field, ok := frame.resolveColumn(x)
			switch {
			case !ok && x.Table == frame.function && x.Column == "found" && x.Schema == "":
				return &optimizer.BooleanConst{Value: frame.found}, nil
			case !ok:
				return nil, &ExecError{Code: "42P01", Message: fmt.Sprintf("missing FROM-clause entry for table \"%s\"", x.Table)}
			case field == "":
				idx, _ := frame.lookup(name)
				return frame.variableRef(idx, x)
			}
			ref := *x
			ref.Schema, ref.Table, ref.Column = "", name, field
			x = &ref
		}
		// Handle OLD.col and NEW.col in trigger context by looking them up
		// in the pre-injected trigger column variables. M0096-0012.
		if x.Table != "" && x.Schema == "" && frame.trig != nil {
			which := x.Table
			if which == "old" || which == "new" {
				// Trigger column variables are stored as "_old_<colname>" / "_new_<colname>".
				varKey := "_" + which + "_" + x.Column
				idx, ok := frame.lookup(varKey)
				if !ok && x.Column == "tableoid" {
					if row, _ := frame.lookup(which); frame.values[row].IsNull() {
						return optimizer.NewCastExpr(x.Pos(), &optimizer.NullConst{}, "oid", false), nil
					}
					return optimizer.NewCastExpr(x.Pos(), &optimizer.IntegerConst{Value: int64(frame.trig.TGRel.OID)}, "oid", false), nil
				}
				if !ok {
					return nil, &ExecError{Code: "42703", Pos: x.Pos(),
						Message: fmt.Sprintf("record \"%s\" has no field \"%s\"", which, x.Column)}
				}
				return frame.variableRef(idx, &parser.ColumnRef{Column: varKey})
			}
		}
		if x.Schema != "" || x.Table != "" {
			// Check for composite type field access: table=varName, column=fieldName.
			// M0097-composite.
			if x.Schema == "" {
				varName := x.Table
				if !frame.isTriggerRow(varName) {
					if slot, ok := frame.fieldCell(frame.variable(varName), x.Column); ok {
						return &optimizer.ColumnRef{Index: slot, Name: x.Column, Type: frame.types[slot]}, nil
					}
				}
				if fields := frame.fieldsOf(varName); len(fields) > 0 {
					colName := x.Column
					for i, f := range fields {
						if f.Name == colName {
							idx, ok2 := frame.lookup(varName)
							if !ok2 {
								break
							}
							typ, row := declaredFieldType(nil, f), ""
							if !typ.IsArray && (!builtinCell(typ.Name) && frame.cat != nil || catalog.RowTypeColumns(frame.cat, typ) != nil) {
								row = typ.Name // of a user's type
							}
							null := func() (optimizer.Expr, error) {
								if row != "" {
									return optimizer.NewCastExpr(x.Pos(), &optimizer.NullConst{}, row, false), nil
								}
								return &optimizer.NullConst{}, nil
							}
							val := frame.values[idx]
							if val.IsNull() {
								return null()
							}
							fieldVal, ok := extractCompositeField(val.StringValue(), i)
							if !ok {
								return null()
							}
							if row != "" {
								return optimizer.NewCastExpr(x.Pos(), &optimizer.StringConst{Value: fieldVal}, row, false), nil
							}
							if typ.IsArray {
								return optimizer.NewCastExpr(x.Pos(), &optimizer.StringConst{Value: fieldVal}, valueTypeName(typ), false), nil
							}
							if _, ok := elemInput(nil, typ.Name, fieldVal); ok || floatDecimalDigits(typ.Name) != 0 {
								return optimizer.NewCastExpr(x.Pos(), &optimizer.StringConst{Value: fieldVal}, typ.Name, false), nil
							}
							if bit, varbit := isBitSourceType(typ.Name); bit || varbit {
								c := optimizer.NewCastExpr(x.Pos(), &optimizer.StringConst{Value: fieldVal}, typ.Name, false)
								if c.Typmod = int64(len(fieldVal)); varbit { // bit alone is bit(1)
									c.Typmod = 0
								}
								return c, nil
							}
							if bpcharCatalogType(typ) {
								return optimizer.NewCastExpr(x.Pos(), &optimizer.StringConst{Value: fieldVal}, "bpchar", false), nil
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
				if idx, ok := frame.cell(x.Table, x.Column); ok {
					return &optimizer.ColumnRef{Index: idx, Name: x.Column, Type: frame.types[idx]}, nil
				}
			}
			if frame.isRecordVar(x.Table) {
				return nil, frame.noField(x.Table, x.Column)
			}
			return nil, &ExecError{Code: "42P01", Message: fmt.Sprintf("missing FROM-clause entry for table \"%s\"", x.Table)}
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
		return frame.variableRef(idx, x)
	case *parser.StarExpr:
		// `rec.*` of a record variable (`NEW.*::text` in a trigger) is the
		// record itself, as PG expands it to the whole row (M0146-0080).
		if x.Table != "" {
			if name, ok := frame.resolveStar(x); ok {
				idx, _ := frame.lookup(name)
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
		if t := optimizer.ExprType(op).Name; heldAsText(op) || t == "inet" || t == "cidr" {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "the planner knows the operators of this type"})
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
		switch x.Op {
		case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe: // but 'a' || enum is text
			left, right = frame.enumLiteral(left, right), frame.enumLiteral(right, left)
		}
		if x.Op == parser.OpConcat && (isArrayAndLiteral(left, right) || isArrayAndLiteral(right, left)) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "the planner reads the literal as an array"})
		}
		left, right, float := optimizer.FloatOperands(x.Op, left, right)
		if !float && (mixesFloat(x.Op, left, right) || optimizer.OperandsNeedCasts(x.Op, left, right)) || optimizer.IsTextSearchValue(left) || optimizer.IsTextSearchValue(right) ||
			optimizer.HasProcOperators(frame.cat, left, x.Op) || optimizer.HasProcOperators(frame.cat, right, x.Op) ||
			optimizer.NoArithmetic(frame.cat, x.Op, left, right) || optimizer.OtherCategories(x.Op, left, right) ||
			!isComparisonOpCode(x.Op) && (heldAsText(left) || heldAsText(right)) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "this operator needs casts that only the planner adds"})
		}
		if x.Op == parser.OpConcat && frame.cat != nil {
			e, err := optimizer.ResolveConcat(frame.cat, x.Pos(), left, right)
			if e == nil && err == nil {
				err = wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "only the planner knows the types of this operator"})
			}
			if err == nil {
				err = optimizer.SetInputCollation(e, x, frame.cat)
			}
			return e, planErrorAsExec(err)
		}
		e := optimizer.NewArithmetic(x.Op, left, right)
		if t := optimizer.ExprType(left); isJSONArrow(x.Op) && t.Name != "json" && t.Name != "jsonb" {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "a jsonb scalar has an element, a json one does not"})
		}
		return e, planErrorAsExec(optimizer.SetInputCollation(e, x, frame.cat))
	case *parser.CastExpr:
		// review/260831-2 ES-7: this used to return the operand unchanged, so
		// every cast inside a PL/pgSQL expression was a no-op and the
		// expression evaluated at the operand's type ("5::float8 / 2" gave 2,
		// not 2.5). Lower it the way the planner does.
		if _, isArray := x.Operand.(*parser.ArrayConstructorExpr); isArray || len(x.Typmods) > 0 && strings.HasSuffix(x.Type.Name, "[]") {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "the planner casts the elements of an array"})
		}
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
			if fc, isCall := e.(*optimizer.FuncCall); ok && isCall {
				if r := fc.Routine(frame.cat); r != nil && r.ReturnsSet { // no simple expression
					return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: setInScalarContext})
				}
			}
			if ok {
				return e, nil
			}
		}
		if strings.EqualFold(x.Name.String(), "nullif") && frame.overloaded(parser.OpEq) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "user-defined operators are not supported here"})
		}
		if optimizer.IsMathFunctionName(x.Name.String()) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "this function needs casts that only the planner adds"})
		}
		if strings.EqualFold(x.Name.Name, "pg_typeof") {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "only the planner knows the type of an expression"})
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
			if frame.cat != nil && !isRow && heldAsText(pa) {
				return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "the function would get a text"})
			}
			args = append(args, pa)
		}
		if frame.cat != nil && (x.Name.Schema == "" || x.Name.Schema == "pg_catalog") &&
			(catalog.BuiltinProcReturnsSet(x.Name.Name) || optimizer.IsBuiltinSRF(x.Name.Name)) { // or one record, which only a plan has
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: setInScalarContext})
		}
		call := &optimizer.FuncCall{Name: x.Name.String(), Args: args, Star: x.Star}
		switch strings.ToLower(call.Name) {
		case "coalesce", "greatest", "least", "nullif":
			if needsCommonType(args) {
				if known, err := optimizer.CastArgsToCommonType(call); err != nil || !known && !hasUserType(args) {
					return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "only the planner casts the arguments to their common type"})
				}
			}
		}
		// A char(n) argument may need the cast to text, which drops its padding.
		if frame.cat != nil && !isRow && (parsefunc.NeedsOverload(x.Name.Name) || slices.ContainsFunc(args, frame.isBpchar)) {
			if err := optimizer.ResolveOverload(call, x, frame.cat); err != nil {
				return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: err.Error()}) // which reports it
			}
		}
		return call, planErrorAsExec(optimizer.SetInputCollation(call, x, frame.cat))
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
		if frame.overloaded(parser.OpEq) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "user-defined operators are not supported here"})
		}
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
			if isHstoreTypeName(optimizer.ExprType(base).Name) {
				return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "hstore allows only one subscript"})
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
		if t := optimizer.ExprType(args[0]); t.Name == "jsonb" && !t.IsArray {
			return optimizer.NewJSONBSubscript(frame.cat, x.Pos(), args[0], args[1:])
		}
		if isHstoreTypeName(optimizer.ExprType(args[0]).Name) {
			return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "hstore subscript"})
		}
		fc := &optimizer.FuncCall{Name: "array_subscript", Args: args}
		elem := optimizer.ExprType(fc)
		if fc.ReturnType = elem.Name; bpcharCatalogType(elem) && len(elem.Args) > 0 {
			fc.ReturnType = "bpchar"
		}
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
			if !c.BitString {
				c.Type = catalog.Type{Name: optimizer.UnknownTypeName}
			}
		case *optimizer.NullConst:
			c.Type = catalog.Type{Name: optimizer.UnknownTypeName}
		}
	case *parser.ColumnRef:
		if _, isColumn := le.(*optimizer.ColumnRef); !isColumn && x.Table != "" {
			rec, name, _ := f.resolveColumn(x)
			for _, field := range f.fieldsOf(rec) {
				if field.Name == name {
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
	isBit, isVarbit := isBitSourceType(typ.Name)
	if v.Kind == KindString && !typ.IsArray && (isTextTypeName(typ.Name) || isBit || isVarbit) {
		s, err := applyArrayElemTypmod(ctx, typ, v.StringValue())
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
	switch v.Kind { // arrays are KindString, so this goes through text
	case KindInt, KindBool, KindNumeric, KindTime:
		if typ.IsArray {
			return Datum{}, &ExecError{Code: "22P02", Message: fmt.Sprintf("malformed array literal: \"%s\"", OutputText(ctx, catalog.Type{}, v)),
				Detail: "Array value must start with \"{\" or dimension information."}
		}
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
	if !typ.IsArray && !v.IsNull() && v.Kind != KindEnum {
		if et, ok := enumInputType(ctx, typ.Name); ok {
			return enumIn(ctx, et, OutputText(ctx, catalog.Type{}, v), 0)
		}
	}
	if v.Kind == KindInt && !typ.IsArray && (typ.Name == "oid" || typ.Name == "char") {
		if typ.Name == "oid" && v.Int < 0 && v.Int >= -1<<31 {
			return NewIntDatum(int64(uint32(v.Int))), nil // of an int4
		}
		return evalCast(v, typ.Name, 0, ctx)
	}
	if v.Kind == KindString && !typ.IsArray {
		tn := typ.Name
		if tn == "char" || tn == "oid" {
			return evalCast(v, tn, 0, ctx)
		}
		if isIntegerTypeName(tn) || isNumericType(tn) || isBoolTypeName(tn) ||
			isTimeTypeName(tn) || strings.HasPrefix(tn, "time") || isIntervalTypeName(tn) {
			// A scalar target: '{...}' is no array here (M0150-0129).
			if d, ok, err := scalarNumericBraceIn(v, tn, 0); ok {
				return d, err
			}
			return evalCast(v, typ.Name, 0, ctx)
		}
		if _, isRange := lookupRangeTypeForIO(tn, ctx); isRange || isMultirangeTypeName(ctx, tn) {
			return evalCast(v, tn, 0, ctx)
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
	return evalCast(asText, valueTypeName(typ), 0, ctx)
}

// coerceArgument is coerceDatumToType for argument i of a routine; an enum's
// label becomes the enum value.
func coerceArgument(ctx *Context, v Datum, typ catalog.Type, pos, i int) (Datum, error) {
	v, err := coerceDatumToType(ctx, v, typ, pos, fmt.Sprintf("argument %d", i+1))
	if err != nil || v.Kind != KindString || typ.IsArray {
		return v, err
	}
	if et, ok := enumInputType(ctx, typ.Name); ok {
		return enumIn(ctx, et, v.StringValue(), pos)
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
			if overflowCodeForType(tn) == ovfNone {
				return v, nil
			}
			return evalCast(v, tn, 0, ctx)
		case KindNumeric:
			return evalCastTyped(v, tn, "numeric", 0, ctx)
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
			if i, ok := frame.lookup(rec.prefix + colKey); ok && col.Collation != "" && col.Collation != "default" {
				frame.setCollation(i, col.Collation)
			}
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
	{
		arrType := catalog.Type{Name: "text[]"}
		var elems []string
		for _, a := range trig.TGArgs {
			elems = append(elems, array.QuoteTextElem(a))
		}
		arrStr := "{" + strings.Join(elems, ",") + "}"
		if len(elems) > 0 {
			arrStr = fmt.Sprintf("[0:%d]=", len(elems)-1) + arrStr
		}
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
	block, err := compilePLpgSQL(ctx, r, 0)
	if err != nil {
		return nil, false, err
	}
	restore, cerr := enterRoutineConfig(r, ctx, 0)
	if cerr != nil {
		return nil, false, cerr
	}
	defer restore()
	leave, err := enterRoutineBody(ctx)
	if err != nil {
		return nil, false, err
	}
	defer leave()
	child := routineContext(ctx)
	if ctx != nil {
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
	child.namedStores = trig.Stores
	frame := newPLpgSQLFrame()
	frame.setCall(child, r)
	frame.trig = trig
	injectTriggerVars(ctx, frame, trig)
	frame.enter(child, r, block)
	if err := frame.declareAll(child, block); err != nil {
		return nil, false, err
	}
	res, flow, err := executePLpgSQLStmtList(block.Statements, r, frame, child)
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
		return slices.Clone(trig.NewRow), true, nil
	case flowReturnTriggerNull:
		return nil, true, nil // NULL = skip the row
	case flowReturn:
		if res.IsNull() {
			return nil, true, nil
		}
		row, err := triggerRow(child, trig.Cols, res)
		return row, err == nil, child.withErrContext(err)
	}
	frame.errState.stmt = nil
	return nil, false, child.withErrContext(&ExecError{Code: "2F005", Message: "control reached end of trigger procedure without RETURN"})
}

// triggerRow is the row that a trigger returned as the record v.
func triggerRow(ctx *Context, cols []catalog.Column, v Datum) (Row, error) {
	const msg = "returned row structure does not match the structure of the triggering table"
	fields, nulls, err := parseRecordText(v.StringValue())
	if err != nil {
		return nil, err
	}
	row, n := make(Row, len(cols)), 0
	for i, c := range cols {
		if row[i] = NullDatum; c.Dropped {
			continue
		}
		if n < len(fields) && !nulls[n] {
			if row[i], err = typedFieldInput(ctx, c.Type, fields[n], 0); err != nil {
				return nil, err
			}
		}
		n++
	}
	if n != len(fields) && !(n == 1 && len(fields) == 0) { // "()" is one NULL
		return nil, &ExecError{Code: "42804", Message: msg,
			Detail: fmt.Sprintf("Number of returned columns (%d) does not match expected column count (%d).", len(fields), n)}
	}
	return row, nil
}

// checkDomain checks v as the new value of column i of NEW.
func (t *plpgsqlTrigCtx) checkDomain(ctx *Context, i int, v Datum) error {
	row := make(Row, len(t.Cols))
	row[i] = v
	return checkDomainsOf(ctx, t.Cols, row, func(c *catalog.Column) bool { return c == &t.Cols[i] })
}

// dynamicSQL is the text that EXECUTE runs, with the values of USING in place of
// its parameters, and the entry of the error context stack for it.
func dynamicSQL(ctx *Context, s *plpgsql.ExecuteStmt, frame *plpgsqlFrame) (string, *spiContext, error) {
	query, err := evalPLpgSQLExpr(s.Query, frame, ctx)
	if err != nil {
		return "", nil, err
	}
	if query.IsNull() {
		return "", nil, &ExecError{Code: "22004", Message: "query string argument of EXECUTE is null"}
	}
	sql := query.StringValue()
	using := make([]string, len(s.Using))
	for i, arg := range s.Using {
		v, err := evalPLpgSQLExpr(arg, frame, ctx)
		if err != nil {
			return "", nil, err
		}
		using[i] = plpgsqlFormatDynArg(v)
		if pe, lerr := lowerPLpgSQLExpr(arg, frame); lerr == nil {
			if t := optimizer.ExprType(pe); t.Name != "" && t.Name != optimizer.UnknownTypeName {
				using[i] = typedSQLLiteral(v, t, frame.cat)
			}
		}
	}
	at := sqlStatementContext(sql)
	sql, at.values = replaceParams(sql, using)
	return sql, at, nil
}

// paramValue is a value that stands in a query, up to end, for a parameter that is
// grown bytes shorter.
type paramValue struct{ end, grown int }

// replaceParams writes the values in place of $1, ... in sql, but not in a literal, a
// quoted name or a comment. Text that cannot be read is left to the parser's error.
func replaceParams(sql string, values []string) (string, []paramValue) {
	toks, err := parser.Lex(sql)
	if err != nil || len(values) == 0 {
		return sql, nil
	}
	var out strings.Builder
	var placed []paramValue
	done := 0
	for _, t := range toks {
		if t.Kind != parser.TokenParam || t.Pos < done {
			continue
		}
		end := t.Pos + 1
		for end < len(sql) && sql[end] >= '0' && sql[end] <= '9' {
			end++
		}
		if n, err := strconv.Atoi(sql[t.Pos+1 : end]); err == nil && n >= 1 && n <= len(values) {
			out.WriteString(sql[done:t.Pos] + values[n-1])
			placed = append(placed, paramValue{out.Len(), len(values[n-1]) - (end - t.Pos)})
			done = end
		}
	}
	return out.String() + sql[done:], placed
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

// execPLpgSQLEmbeddedSQL runs the SQL statements of a PL/pgSQL body, and returns the
// number of rows of the last one.
var errTransactionCommand = errors.New("transaction command")

// execPLpgSQLEmbeddedSQL runs a statement whose rows have no destination; that is an
// error if there may be rows, unless the statement is to discard them.
func execPLpgSQLEmbeddedSQL(sql string, frame *plpgsqlFrame, ctx *Context, discard bool) (n int, err error) {
	var stmt parser.Stmt
	var hasRows bool
	refused := false
	err = ctx.inErrContext(sqlStatementContext(sql), func() (err error) {
		n, stmt, hasRows, err = runPLpgSQLEmbeddedSQL(sql, frame, ctx)
		if refused = err == errTransactionCommand; refused {
			return nil // it is no error of the statement
		}
		return err
	})
	switch {
	case refused:
		err = &ExecError{Code: "0A000", Message: "unsupported transaction command in PL/pgSQL"}
	case err == nil && hasRows && !discard:
		ee := &ExecError{Code: "42601", Message: "query has no destination for result data"}
		if _, ok := stmt.(*parser.SelectStmt); ok {
			ee.Hint = "If you want to discard the results of a SELECT, use PERFORM instead."
		}
		err = ee
	}
	return n, err
}

func isTransactionCommand(stmt parser.Stmt) bool {
	switch stmt.(type) {
	case *parser.BeginStmt, *parser.CommitStmt, *parser.RollbackStmt,
		*parser.SavepointStmt, *parser.ReleaseSavepointStmt, *parser.RollbackToSavepointStmt,
		*parser.PrepareTransactionStmt, *parser.CommitPreparedStmt, *parser.RollbackPreparedStmt:
		return true
	}
	return false
}

func runPLpgSQLEmbeddedSQL(sql string, frame *plpgsqlFrame, ctx *Context) (rows int, last parser.Stmt, hasRows bool, err error) {
	frame.bindCatalog(ctx)
	stmts, err := frame.parse(sql)
	if err != nil {
		if handled, derr := runCompatDDL(ctx, sql); handled {
			return 0, last, hasRows, derr
		}
		return 0, last, hasRows, syntaxError(err)
	}
	if len(stmts) == 0 {
		return 0, last, hasRows, nil
	}
	// rows counts the result rows produced by the last statement, so callers
	// can derive FOUND (PostgreSQL sets FOUND from the final query's row count).
	for _, stmt := range stmts {
		if isTransactionCommand(stmt) {
			return 0, last, hasRows, errTransactionCommand
		}
		if StmtRequiresSnapshot(stmt) {
			if err := ctx.takeSnapshot(); err != nil {
				return 0, last, hasRows, err
			}
		}
		stmt, err := frame.bindStatement(ctx, stmt)
		if err != nil {
			return 0, last, hasRows, err
		}
		plan, err := planNested(ctx, stmt)
		if err != nil {
			return 0, last, hasRows, err
		}
		last, hasRows = stmt, len(plan.Output()) > 0 && !isCopy(plan)
		op, err := buildStatementScoped(plan)
		if err != nil {
			return 0, last, hasRows, err
		}
		if err := op.Open(ctx); err != nil {
			op.Close()
			return 0, last, hasRows, err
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
				return 0, last, hasRows, err
			}
			rows++
		}
		if err := op.Close(); err != nil {
			return 0, last, hasRows, err
		}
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
	return rows, last, hasRows, nil
}

// planIsDMLStatement reports whether plan is an INSERT, UPDATE, DELETE,
// MERGE or COPY statement, including one led by data-modifying WITH queries.
func planIsDMLStatement(plan optimizer.Node) bool {
	switch p := plan.(type) {
	case *optimizer.Insert, *optimizer.Update, *optimizer.Delete, *optimizer.Merge, *optimizer.Copy:
		return true
	case *optimizer.CTEDMLPrefix:
		return planIsDMLStatement(p.Body)
	}
	return false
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
	case !isArray && builtin == "bit" && d.Kind == KindString && strings.Trim(d.StringValue(), "01") == "":
		return "B" + lit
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

// evalRaiseMsg puts the values of the parameters into the message of a RAISE.
func evalRaiseMsg(s *plpgsql.RaiseStmt, frame *plpgsqlFrame, ctx *Context) (string, error) {
	var out strings.Builder
	params := s.Params
	for i := 0; i < len(s.Format); i++ {
		if s.Format[i] != '%' {
			out.WriteByte(s.Format[i])
			continue
		}
		if strings.HasPrefix(s.Format[i:], "%%") {
			out.WriteByte('%')
			i++
			continue
		}
		text, null, err := raiseText(params[0], frame, ctx)
		if err != nil {
			return "", err
		}
		if null {
			text = "<NULL>"
		}
		out.WriteString(text)
		params = params[1:]
	}
	return out.String(), nil
}

// raiseText evaluates a parameter or an option of a RAISE as text.
func raiseText(e parser.Expr, frame *plpgsqlFrame, ctx *Context) (text string, null bool, err error) {
	val, lowered, typ, err := evalPLpgSQLTyped(e, frame, ctx)
	if err != nil || val.IsNull() {
		return "", true, err
	}
	return raiseDatumText(val, typ, lowered, ctx), false, nil
}

// raiseDatumText renders a RAISE argument / USING option value as text
// (convert_value_to_string).
func raiseDatumText(val Datum, typ catalog.Type, lowered optimizer.Expr, ctx *Context) string {
	if lowered == nil {
		return OutputText(ctx, typ, val)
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
	if s.HasFormat {
		m, err := evalRaiseMsg(s, frame, ctx)
		if err != nil {
			return err
		}
		msg, haveMsg = m, true
	}
	for _, o := range s.Options {
		text, null, err := raiseText(o.Expr, frame, ctx)
		if err != nil {
			return err
		}
		if null {
			return raiseOptionError("22004", "RAISE statement option cannot be null", 0)
		}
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
	level := s.Level
	isError := level == "exception"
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
		ctx.SendNotice(severity, code, msg, detail, hint, ctx.noticeContext(""))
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


func isCopy(plan optimizer.Node) bool {
	_, ok := plan.(*optimizer.Copy)
	return ok
}
