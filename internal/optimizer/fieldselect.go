package optimizer

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// FieldSelectFuncName is the internal function the planner emits for a
// composite field selection it cannot resolve statically: the executor
// parses the operand's record text and returns field Args[1] (0-based),
// cast to the call's ReturnType. Args[2] carries the field name for
// EXPLAIN, which renders the call as `(arg).field` (M0146-0047b).
const FieldSelectFuncName = "__goopg_field_select"

// resolveFieldSelect resolves `(expr).field` — PG's transformIndirection
// handing one attr_name step to ParseFuncOrColumn, which builds a
// FieldSelect against the operand's composite type (parse_func.c). The
// cases, most specific first:
//
//   - a whole-row reference `(b).x` / `(b.*).x` (the operand resolves to the
//     relation's RowExpr): the column itself — PG's FieldSelect over a
//     whole-row Var, which the planner reduces to the Var;
//   - an anonymous row constructor `(ROW(1,2)).f1`: the element; an
//     anonymous record's fields are f1..fN;
//   - a row constructor cast to a composite type `(ROW(1,'z')::t).q`: the
//     element, cast to the field's type;
//   - any other composite-typed value (a column, a function result): a
//     run-time extraction (FieldSelectFuncName).
//
// The resolver's own precedence decides what a bare `(b)` names: a column
// first, then a relation (transformColumnRef), as for any other reference.
func resolveFieldSelect(x *parser.FieldSelect, ctx *resolveContext) (Expr, error) {
	field := x.Field
	arg, err := resolveExpr(x.Arg, ctx)
	if err != nil {
		return nil, err
	}

	// Whole-row reference to a relation: the RowExpr's elements are the
	// relation's columns.
	if relName, pulled, ok := fieldSelectRelationName(x.Arg, ctx); ok {
		if row, isRow := arg.(*RowExpr); isRow {
			for i, el := range row.Elems {
				name := fieldSelectElemName(el)
				if i < len(row.Aliases) {
					name = row.Aliases[i]
				} else if pulled != nil {
					name = pulled.names[i]
				}
				if name == field {
					return el, nil
				}
			}
			return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703", // unknown_attribute
				Message: fmt.Sprintf("column %s.%s does not exist", relName, field)}
		}
	}

	return fieldSelectOnArg(x, arg, ctx)
}

// resolveFieldSelectAfterAggregate is resolveFieldSelect over an aggregate's
// output: `(b).x` on a relation is the qualified column `b.x`, which the
// grouped-output resolution already maps onto its GROUP BY slot; any other
// operand resolves through the aggregate surface first.
func resolveFieldSelectAfterAggregate(x *parser.FieldSelect, agg *aggregateSurface) (Expr, error) {
	if _, _, ok := fieldSelectRelationName(x.Arg, agg.input); ok {
		if row, err := resolveExpr(x.Arg, agg.input); err == nil {
			if _, isRow := row.(*RowExpr); isRow {
				parts := []string{fieldSelectRelationRef(x.Arg), x.Field}
				if sx, ok := x.Arg.(*parser.StarExpr); ok && sx.Schema != "" {
					parts = append([]string{sx.Schema}, parts...)
				}
				return resolveExprAfterAggregate(parser.NewColumnRef(x.Pos(), parts), agg)
			}
		}
	}
	arg, err := resolveExprAfterAggregate(x.Arg, agg)
	if err != nil {
		return nil, err
	}
	return fieldSelectOnArg(x, arg, agg.input)
}

// fieldSelectRelationRef is the relation name a bare `(b)` / `(b.*)` operand
// is written with.
func fieldSelectRelationRef(arg parser.Expr) string {
	switch a := arg.(type) {
	case *parser.ColumnRef:
		return a.Column
	case *parser.StarExpr:
		return a.Table
	}
	return ""
}

// fieldSelectOnArg selects the field from an already-resolved operand that is
// not a relation's whole-row reference.
func fieldSelectOnArg(x *parser.FieldSelect, arg Expr, ctx *resolveContext) (Expr, error) {
	field := x.Field
	// The row of a relation, that a subquery which was pulled up returned.
	if row, ok := arg.(*RowExpr); ok {
		if names := row.namesOfFields(ctx.cat); names != nil {
			if i := slices.Index(names, field); i >= 0 {
				return row.Elems[i], nil
			}
			msg := fmt.Sprintf("could not identify column %q in record data type", field)
			if row.RowTypeOID != 0 {
				msg = fmt.Sprintf("column %q not found in data type %s", field, exprType(row).Name)
			}
			return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703", Message: msg}
		}
	}
	// Anonymous row constructor: fields f1..fN.
	if elems, ok := anonymousRowElems(arg); ok {
		if n, ok := anonymousRecordFieldOrdinal(field); ok && n <= len(elems) {
			return elems[n-1], nil
		}
		return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703",
			Message: fmt.Sprintf("could not identify column %q in record data type", field)}
	}

	typ := exprType(arg)
	if p, isParam := arg.(*ParamRef); isParam && typ.Name == UnknownTypeName && paramTyper(ctx.cat) == nil {
		if _, declared := paramDeclaredType(ctx.cat, p.Number); !declared {
			return nil, &PlanError{Pos: p.pos, Code: "42P02", Message: fmt.Sprintf("there is no parameter $%d", p.Number)}
		}
	}
	if p, isParam := arg.(*ParamRef); isParam && (typ.Name == "" || typ.Name == "unknown") {
		// Inside a SQL function body $n carries the argument's declared type
		// (sql_fn_parser_setup), so `($1).f` / `(s).f` selects from the
		// argument's composite type. M0148-0001j4 item (3).
		if declared, ok := paramDeclaredType(ctx.cat, p.Number); ok {
			typ = declared
		}
	}
	fields, ok := compositeTypeFields(ctx.cat, typ)
	outRecord := false
	if !ok {
		fields, ok = outParamRecordFields(ctx.cat, arg)
		outRecord = ok
	}
	if !ok {
		display := typ.Name
		if display == "" {
			display = "unknown"
		}
		if strings.EqualFold(display, "record") {
			return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703",
				Message: fmt.Sprintf("could not identify column %q in record data type", field)}
		}
		return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42809",
			Message: fmt.Sprintf("column notation .%s applied to type %s, which is not a composite type",
				field, catalog.ArgTypeDisplayAlias(display))}
	}
	idx := -1
	for i, f := range fields {
		if f.name == field {
			idx = i
			break
		}
	}
	if idx < 0 {
		if outRecord || typ.Record != nil {
			return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703",
				Message: fmt.Sprintf("could not identify column %q in record data type", field)}
		}
		return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703",
			Message: fmt.Sprintf("column %q not found in data type %s", field, typ.Name)}
	}
	ft := fields[idx].typ
	if typmod := encodeTypmod(ft.Name, ft.Args); typmod != 0 {
		ft.Name = elemWithTypmod(ft.Name, typmod) // without its length, char(3) is the type of one byte
	}
	if ft.RowTypeOID != 0 { // a FuncCall has only a name, that can need the schema
		ft.Name = parsefunc.NewCatalog(ctx.cat).GoopgTypeName(ft.RowTypeOID)
	}

	// A row constructor cast to the composite type: the element, cast to
	// the field's type.
	if c, isCast := arg.(*CastExpr); isCast {
		if elems, ok := anonymousRowElems(c.Operand); ok && idx < len(elems) {
			el := elems[idx]
			if ft.IsArray && len(ft.Args) > 0 {
				return castArrayTypmod(ctx.cat, x.Pos(), el, ft.Name, encodeTypmod(ft.Name, ft.Args))
			}
			return &CastExpr{pos: x.Pos(), Operand: el, TargetType: typeNameWithArray(ft),
				SourceType: exprType(el).Name, Typmod: encodeTypmod(ft.Name, ft.Args)}, nil
		}
	}

	return &FuncCall{pos: x.Pos(), Name: FieldSelectFuncName, ReturnType: typeNameWithArray(ft), ReturnArgs: ft.Args,
		Args: []Expr{arg, &IntegerConst{pos: x.Pos(), Value: int64(idx)}, &StringConst{pos: x.Pos(), Value: field}}}, nil
}

// fieldSelectRelationName reports the relation a bare `(b)` / `(b.*)`
// operand names, when it names one in scope and no column of that name
// exists (a column wins, as in transformColumnRef). A pulled-up item is returned
// too, as the row's elements do not have the names of its columns.
func fieldSelectRelationName(arg parser.Expr, ctx *resolveContext) (string, *pulledDerivedRel, bool) {
	var name string
	switch a := arg.(type) {
	case *parser.ColumnRef:
		if a.Table != "" || a.Schema != "" {
			return "", nil, false
		}
		name = a.Column
	case *parser.StarExpr:
		if a.Table == "" {
			return "", nil, false
		}
		name = a.Table
	default:
		return "", nil, false
	}
	for cur := ctx; cur != nil; cur = cur.parent {
		if r := pulledDerivedAliasMatches(cur, name, ""); r != nil {
			return r.alias, r, true
		}
		for _, b := range cur.bindings {
			if b.pulledHidden {
				continue
			}
			alias := b.alias
			if alias == "" && b.table != nil {
				alias = b.table.Name
			}
			if alias != name {
				continue
			}
			return name, nil, true
		}
	}
	return "", nil, false
}

// fieldSelectElemName is the column name a whole-row element reads. A shape
// check on one node, not a walker.
func fieldSelectElemName(e Expr) string {
	if c, ok := e.(*ColumnRef); ok {
		return c.Name
	}
	if c, ok := e.(*OuterColumnRef); ok {
		return c.Name
	}
	return ""
}

// namesOfFields are the names of the fields of the row of a relation, or nil.
func (r *RowExpr) namesOfFields(cat catalog.Catalog) []string {
	names := r.FieldNames
	if fields, ok := compositeTypeFields(cat, exprType(r)); ok && r.RowTypeOID != 0 {
		names = nil
		for _, f := range fields {
			names = append(names, f.name)
		}
	}
	if r.Constructor || len(names) != len(r.Elems) {
		return nil
	}
	return names
}

// withElems is the same row with other expressions for its elements.
func (r *RowExpr) withElems(elems []Expr) *RowExpr {
	out := *r
	out.Elems = elems
	return &out
}

// recordType is the type record with the fields of the row.
func (r *RowExpr) recordType() catalog.Type {
	names := r.FieldNames
	if r.Constructor || len(names) != len(r.Elems) {
		names = nil
	}
	return recordOf(names, r.Elems)
}

func recordOf(names []string, elems []Expr) catalog.Type {
	f := &catalog.RecordFields{Names: names, Types: make([]catalog.Type, len(elems))}
	for i, e := range elems {
		f.Types[i] = exprType(e)
		if len(names) < len(elems) {
			f.Names = append(f.Names[:i:i], "f"+strconv.Itoa(i+1))
		}
	}
	return catalog.Type{Name: "record", Record: f}
}

// recordTypeOfCall is the type of a call that returns a record.
func recordTypeOfCall(x *FuncCall) catalog.Type {
	if x.Name == FieldSelectFuncName {
		if n, ok := x.Args[1].(*IntegerConst); ok {
			if of := exprType(x.Args[0]).Record; of != nil && int(n.Value) < len(of.Types) {
				return of.Types[n.Value]
			}
		}
	} else if elems, ok := anonymousRowElems(x); ok {
		return recordOf(nil, elems)
	}
	return catalog.Type{Name: "record", Record: x.Record}
}

// anonymousRowElems returns the elements of an anonymous row constructor:
// the implicit `(a, b)` (RowExpr) or `ROW(a, b)` (a call named row).
// A shape check on one node, not a walker.
func anonymousRowElems(e Expr) ([]Expr, bool) {
	if r, ok := e.(*RowExpr); ok {
		return r.Elems, true
	}
	if f, ok := e.(*FuncCall); ok && strings.EqualFold(f.Name, "row") {
		return f.Args, true
	}
	return nil, false
}

// anonymousRecordFieldOrdinal parses an anonymous record's field name fN.
func anonymousRecordFieldOrdinal(field string) (int, bool) {
	if len(field) < 2 || field[0] != 'f' {
		return 0, false
	}
	n, err := strconv.Atoi(field[1:])
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// outParamRecordFields lists the fields of a user function call's record
// result when the function has several output parameters: its OUT and INOUT
// parameters in declaration order, as get_expr_result_type builds the
// row type from proallargtypes / proargnames (funcapi.c). M0146-0165.
func outParamRecordFields(cat catalog.Catalog, arg Expr) ([]compositeField, bool) {
	fc, ok := arg.(*FuncCall)
	if !ok || cat == nil {
		return nil, false
	}
	r := fc.Routine(cat)
	if r == nil {
		if r = builtinCallRoutine(fc); r == nil {
			return nil, false
		}
	}
	out := outRecordOf(r)
	if out == nil {
		return nil, false
	}
	return fieldsOfRecord(out), true
}

func fieldsOfRecord(r *catalog.RecordFields) []compositeField {
	out := make([]compositeField, len(r.Names))
	for i, name := range r.Names {
		out[i] = compositeField{name: name, typ: r.Types[i]}
	}
	return out
}

// outRecordOf are the fields of the record that r returns, nil if it has not
// several output parameters.
func outRecordOf(r *catalog.Routine) *catalog.RecordFields {
	var f catalog.RecordFields
	for i, t := range r.ArgTypes {
		if i >= len(r.ArgModes) || r.ArgModes[i] != "o" && r.ArgModes[i] != "b" {
			continue
		}
		name := ""
		if i < len(r.ArgNames) {
			name = r.ArgNames[i]
		}
		f.Names, f.Types = append(f.Names, name), append(f.Types, t)
	}
	if len(f.Names) < 2 {
		return nil
	}
	return &f
}

// builtinCallRoutine is the routine of a call of a built-in function that returns a set
// or has OUT parameters.
func builtinCallRoutine(fc *FuncCall) *catalog.Routine {
	if strings.EqualFold(fc.Name, "unnest") && len(fc.Args) == 1 && isTSVector(fc.Args[0]) {
		return catalog.BuiltinSRFRoutine("tsvector_unnest")
	}
	return catalog.BuiltinSRFRoutine(fc.Name)
}

type compositeField struct {
	name string
	typ  catalog.Type
}

// compositeTypeFields lists typ's fields when it is a composite type: a
// CREATE TYPE ... AS (...) type, or a table's row type.
func compositeTypeFields(cat catalog.Catalog, typ catalog.Type) ([]compositeField, bool) {
	if r := typ.Record; r != nil && !typ.IsArray && !strings.HasSuffix(typ.Name, "[]") {
		return fieldsOfRecord(r), true
	}
	cols, ok := catalog.CompositeColumns(cat, typ)
	out := make([]compositeField, len(cols))
	for i, c := range cols {
		out[i] = compositeField{name: c.Name, typ: c.Type}
	}
	return out, ok
}

// typeNameWithArray spells t as a cast target name.
func typeNameWithArray(t catalog.Type) string {
	if t.IsArray {
		return arrayNameOf(t)
	}
	return t.Name
}

// fieldSelectErrPos is where PG's caret points for a field-selection error:
// the operand inside the parentheses (`(c).nope` marks the c), not the '('.
func fieldSelectErrPos(x *parser.FieldSelect) int {
	if x.Arg != nil {
		return x.Arg.Pos()
	}
	return x.Pos()
}

// paramDeclaredType walks the catalog wrapper chain (peeling Unwrap, like
// currentTempOwner) for the declared type of parameter $n — set for a SQL
// function body, PREPARE's type list and the Parse message's type OIDs
// (catalog.SearchPathCatalog.ParamTypes).
func paramDeclaredType(cat catalog.Catalog, n int) (catalog.Type, bool) {
	type carrier interface {
		ParamDeclaredType(n int) (catalog.Type, bool)
	}
	type unwrapper interface{ Unwrap() catalog.Catalog }
	for cat != nil {
		if c, ok := cat.(carrier); ok {
			if t, ok := c.ParamDeclaredType(n); ok {
				return t, true
			}
		}
		u, ok := cat.(unwrapper)
		if !ok {
			break
		}
		cat = u.Unwrap()
	}
	return catalog.Type{}, false
}

// paramType is the type a ParamRef records: the declared one, the one its
// first use gave it (ParamTyper), or "unknown".
func paramType(cat catalog.Catalog, n int) catalog.Type {
	if t, ok := paramDeclaredType(cat, n); ok {
		return t
	}
	if pt := paramTyper(cat); pt != nil {
		if t, ok := pt.ParamType(n); ok {
			return t
		}
	}
	return unknownType()
}

// literalType is the type of a quoted literal: B'…' and X'…' are bit, anything
// else is unknown until coerced.
func literalType(bitString bool) catalog.Type {
	if bitString {
		return catalog.Type{Name: "bit"}
	}
	return unknownType()
}
