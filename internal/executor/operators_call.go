package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
)

// callOp executes `CALL proc(...)` (M0015 Stage B).
type callOp struct {
	plan    *optimizer.Call
	ctx     *Context
	routine *catalog.Routine
	args    []Datum
	done    bool
}

func newCallOp(p *optimizer.Call) *callOp {
	return &callOp{plan: p}
}

func (o *callOp) Schema() optimizer.Schema {
	if o.routine == nil {
		return nil
	}
	var schema optimizer.Schema
	for i, mode := range o.routine.ArgModes {
		if mode == "o" || mode == "b" {
			colName := ""
			if i < len(o.routine.ArgNames) {
				colName = o.routine.ArgNames[i]
			}
			colType := catalog.Type{Name: "text"}
			if i < len(o.routine.ArgTypes) {
				colType = o.routine.ArgTypes[i]
			}
			schema = append(schema, optimizer.SchemaColumn{
				Name: colName,
				Type: colType,
			})
		}
	}
	// Return nil (not empty slice) when no OUT params — prevents RowDescription
	// from being sent, which causes psql to show "--\n(0 rows)" for IN-only procedures.
	return schema // nil if no OUT params appended
}

func (o *callOp) Open(ctx *Context) error {
	o.ctx = ctx

	// Resolved at Open time so that Schema() can report the OUT and INOUT
	// columns before Next().
	fc := o.plan.Func
	r := boundRoutine(fc, ctx)
	if r == nil {
		return &ExecError{Code: "XX000", Pos: fc.Pos(), Message: fmt.Sprintf("cache lookup failed for function %d", fc.RoutineOID)}
	}
	if err := checkRoutineExecute(ctx, r, r.Name); err != nil {
		return err
	}
	o.routine = r
	o.args = make([]Datum, len(fc.Args))
	for i, a := range fc.Args {
		if i < len(r.ArgModes) && r.ArgModes[i] == "o" {
			o.args[i] = NullDatum // not evaluated (ExecuteCallStmt)
			continue
		}
		var err error
		if o.args[i], err = evalExprSlot(a, nil, ctx); err != nil {
			return err
		}
	}
	return nil
}

func (o *callOp) Close() error { return nil }

func (o *callOp) Next() (TupleSlot, error) {
	if o.done {
		return nil, EOF
	}
	o.done = true
	if o.routine == nil {
		return nil, nil
	}

	r := o.routine

	// SQL-language procedures: execute each statement with bound params.
	if strings.EqualFold(r.Language, "sql") {
		var callPos int
		if o.plan != nil && o.plan.Stmt != nil {
			callPos = o.plan.Stmt.Pos()
		}
		leave, derr := enterRoutineBody(o.ctx, callPos)
		if derr != nil {
			return nil, derr
		}
		lastRow, err := executeSQLProcedureReturning(r, o.args, o.ctx, callPos)
		leave()
		if err != nil {
			return nil, err
		}
		// Return a tuple matching the OUT-param schema (empty for IN-only procedures).
		sch := o.Schema()
		if sch == nil || len(sch) == 0 {
			return nil, EOF
		}
		// Map OUT/INOUT columns from the last statement's result row.
		// outIdx tracks which column in the last-row corresponds to which OUT column.
		result := make(Row, len(sch))
		outIdx := 0
		for i := range result {
			if outIdx < len(lastRow) {
				result[i] = lastRow[outIdx]
				outIdx++
			}
		}
		return asSlot(sch, result), nil
	}

	block, err := parsePLpgSQLBody(r.Body)
	if err != nil {
		return nil, &ExecError{Code: "P0000", Pos: o.plan.Stmt.Pos(),
			Message: fmt.Sprintf("invalid PL/pgSQL body for procedure %s: %v", r.QualifiedName(), err)}
	}

	child := NewContext()
	if o.ctx != nil {
		*child = *o.ctx
	}
	// The procedure body is not top-level (PG executes it through SPI).
	leave, derr := enterRoutineBody(child, o.plan.Stmt.Pos())
	if derr != nil {
		return nil, derr
	}
	defer leave()
	restore, cerr := enterRoutineConfig(r, child, o.plan.Stmt.Pos())
	if cerr != nil {
		return nil, cerr
	}
	defer restore()
	if len(r.Config) > 0 {
		// ExecuteCallStmt: a procedure with SET clauses runs atomically —
		// fmgr_security_definer's GUC nest level cannot survive a
		// transaction boundary — so COMMIT / ROLLBACK inside it raise 2D000.
		child.PLpgSQLCommitChain = nil
	}
	child.Params = make([]Datum, len(r.ArgTypes))
	bindRoutineScope(child, r, nil) // the caller's $n types are not this body's
	frame := newPLpgSQLFrame()

	// o.args is POSITION-aligned (resolve() scatters, reorders and pads it to
	// one datum per declared parameter), so a parameter reads its own slot.
	// Walking it with a separate cursor that skipped OUT positions shifted
	// every IN/INOUT parameter that follows an OUT one: `CALL p(1, NULL, 2)`
	// on `p(a int, OUT b int, c int)` bound c to the OUT placeholder NULL
	// instead of 2 (review/260831-2 EO1-1).
	for i := 0; i < len(r.ArgTypes); i++ {
		declared := normalizeCatalogType(r.ArgTypes[i])
		mode := "i"
		if i < len(r.ArgModes) {
			mode = r.ArgModes[i]
		}

		switch mode {
		case "o":
			// OUT param: no caller value, default to NULL.
			child.Params[i] = NullDatum
			if i < len(r.ArgNames) && r.ArgNames[i] != "" {
				_ = frame.add(r.ArgNames[i], declared, NullDatum)
			}
		case "b":
			// INOUT param: caller provides a value.
			if i >= len(o.args) {
				return nil, &ExecError{Code: "42P13", Pos: o.plan.Stmt.Pos(),
					Message: "not enough arguments for procedure"}
			}
			coerced, err := coerceDatumToType(o.args[i], declared, o.plan.Stmt.Pos(), fmt.Sprintf("argument %d", i+1))
			if err != nil {
				return nil, err
			}
			child.Params[i] = coerced
			if i < len(r.ArgNames) {
				if err := frame.add(r.ArgNames[i], declared, coerced); err != nil {
					return nil, &ExecError{Code: "42P13", Pos: o.plan.Stmt.Pos(), Message: err.Error()}
				}
			}
		default:
			// IN param: caller provides a value.
			if i >= len(o.args) {
				return nil, &ExecError{Code: "42P13", Pos: o.plan.Stmt.Pos(),
					Message: "not enough arguments for procedure"}
			}
			coerced, err := coerceDatumToType(o.args[i], declared, o.plan.Stmt.Pos(), fmt.Sprintf("argument %d", i+1))
			if err != nil {
				return nil, err
			}
			child.Params[i] = coerced
			if i < len(r.ArgNames) {
				if err := frame.add(r.ArgNames[i], declared, coerced); err != nil {
					return nil, &ExecError{Code: "42P13", Pos: o.plan.Stmt.Pos(), Message: err.Error()}
				}
			}
		}
	}

	for _, d := range block.Declarations {
		typ := catalogTypeFromColumnType(d.Type)
		value := NullDatum
		if d.Default != nil {
			value, err = evalPLpgSQLExpr(d.Default, frame, child)
			if err != nil {
				return nil, err
			}
		}
		value, err = plpgsqlAssignCoerce(value, typ, d.Pos(), fmt.Sprintf("variable %q", d.Name), child)
		if err != nil {
			return nil, err
		}
		if err := frame.add(d.Name, typ, value); err != nil {
			return nil, &ExecError{Code: "42P13", Pos: d.Pos(), Message: err.Error()}
		}
	}

	_, _, err = executePLpgSQLStmtList(block.Statements, r, frame, child)
	if o.ctx != nil {
		// The body may have ended the transaction and started another.
		o.ctx.Tx, o.ctx.Snap = child.Tx, child.Snap
	}
	if err != nil {
		return nil, err
	}

	// Build output row from OUT/INOUT parameters.
	if len(r.ArgModes) == 0 {
		return nil, nil
	}
	outRow := make(Row, 0, len(r.ArgModes))
	for i, mode := range r.ArgModes {
		if mode == "o" || mode == "b" {
			name := ""
			if i < len(r.ArgNames) {
				name = r.ArgNames[i]
			}
			if name != "" {
				if idx, ok := frame.lookup(name); ok {
					outRow = append(outRow, frame.values[idx])
				} else {
					outRow = append(outRow, NullDatum)
				}
			} else {
				outRow = append(outRow, NullDatum)
			}
		}
	}
	return asSlot(o.Schema(), outRow), nil
}

// routineArgListStr formats arg types as "(type1, type2)" for error messages,
// using canonical PG type names (e.g. "int4" → "integer").
func routineArgListStr(argTypes []catalog.Type) string {
	if len(argTypes) == 0 {
		return "()"
	}
	parts := make([]string, len(argTypes))
	for i, t := range argTypes {
		parts[i] = canonicalTypeName(t.Name, 0)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// funcArgModes converts a parsed function/procedure argument list into the
// parallel "i"/"o"/"b"/"v" mode strings catalog.Routine.ArgModes expects
// (mirrors the per-arg switch CREATE FUNCTION/PROCEDURE use when building a
// new routine). ALTER/DROP FUNCTION and COMMENT ON FUNCTION resolve existing
// routines by the same identity-argument list PG's
// pg_get_function_identity_arguments emits — which still carries OUT
// parameters — so a Lookup/ResolveBySig stub needs modes populated for
// Routine.Signature() to exclude them from the match the way
// pg_proc.proargtypes does.
func funcArgModes(args []parser.FunctionArg) []string {
	modes := make([]string, len(args))
	for i, a := range args {
		switch a.Mode {
		case parser.FuncArgOut:
			modes[i] = "o"
		case parser.FuncArgInout:
			modes[i] = "b"
		case parser.FuncArgVariadic:
			modes[i] = "v"
		default:
			modes[i] = "i"
		}
	}
	return modes
}

// routineArgTypeName renders a parsed argument type the same way
// execCreateFunction/execCreateProcedure build catalog.Routine.ArgTypes[i].Name:
// the array suffix is baked into the string (Signature() compares Name only,
// it does not consult catalog.Type.IsArray), so an ALTER/DROP/COMMENT lookup
// must reproduce that exact string to match a stored array-typed signature.
func routineArgTypeName(t parser.ColumnType) string {
	// M0119-0006 (deferral row 1344): the parser already lowercases unquoted
	// TokenIdent (identText) and preserves TokenQuotedIdent verbatim, so the
	// old strings.ToLower here was a no-op for unquoted names and destructive
	// for quoted ones — it folded `CREATE FUNCTION f(offpath."MyType")` to
	// "mytype". Drop the fold: every downstream consumer (Signature(),
	// TypeNameToOID, ArgTypeDisplayAlias) resolves case-insensitively, and
	// format_type_be (postgres/src/backend/utils/adt/format_type.c:343) emits
	// pg_type.typname verbatim through quote_identifier.
	name := t.Name
	if t.IsArray {
		name += "[]"
	}
	return name
}

// argTypeSchema returns the namespace an argument type belongs to, for the
// regprocedure output path's format_type_be arg-type qualification (deferral
// row 1342). An EXPLICITLY qualified name (ColumnType.Schema) is returned
// verbatim — never re-lowered: the parser case-folded an UNQUOTED qualifier
// (identText lowercases) but PRESERVED case for a quoted `"OffPath".mytype`.
// A BARE name is resolved against the user-type registries at capture time
// (deferral row 1343): the element type's NamespaceOID — populated at CREATE
// TYPE/DOMAIN and at startup reload — maps to its owner schema, mirroring PG's
// format_type.c:318 get_namespace_name_or_temp(typeform->typnamespace). The
// probe order (enum → domain → composite → range → multirange) matches
// userTypeOIDForName (expr.go); a bare BUILTIN name hits no registry and keeps
// "" (equivalent rendering: the renderer treats "" and "pg_catalog"
// identically). A pg_catalog-qualified name yields "pg_catalog" so the
// renderer's builtin-alias + never-qualify arms apply.
func argTypeSchema(t parser.ColumnType, cat catalog.Catalog, dbOid uint32) string {
	if t.Schema != "" {
		return t.Schema
	}
	// Bare name: probe the ELEMENT type's owner schema. Key on the raw element
	// name (before routineArgTypeName bakes the "[]"); strip a trailing "[]"
	// if one is present — the schema is the element type's.
	name := t.Name
	if base, isArray := splitArraySuffix(name); isArray {
		name = base
	}
	if et, ok := cat.LookupEnum(name, dbOid); ok {
		return cat.SchemaNameForOID(et.NamespaceOID)
	}
	if dom, ok := cat.LookupDomain(name, dbOid); ok {
		return cat.SchemaNameForOID(dom.NamespaceOID)
	}
	if ct := cat.LookupCompositeType(name, dbOid); ct != nil {
		return cat.SchemaNameForOID(ct.NamespaceOID)
	}
	if rt, ok := cat.LookupRangeType(name, dbOid); ok {
		return cat.SchemaNameForOID(rt.NamespaceOID)
	}
	if rt, ok := cat.LookupRangeTypeByMultirangeName(name); ok {
		return cat.SchemaNameForOID(rt.NamespaceOID)
	}
	return ""
}

// parsedBodyPath is Routine.BodyPath for a new routine.
func parsedBodyPath(ctx *Context, parsed bool) []string {
	sp, ok := ctxPlanCatalogBase(ctx).(*catalog.SearchPathCatalog)
	if !parsed || !ok {
		return nil
	}
	if sp.OperatorSchemas != nil {
		return sp.OperatorSchemas()
	}
	if sp.GetSchemas != nil {
		return sp.GetSchemas()
	}
	return nil
}
