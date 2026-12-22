package optimizer

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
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
	field := strings.ToLower(x.Field)
	arg, err := resolveExpr(x.Arg, ctx)
	if err != nil {
		return nil, err
	}

	// Whole-row reference to a relation: the RowExpr's elements are the
	// relation's columns.
	if relName, ok := fieldSelectRelationName(x.Arg, ctx); ok {
		if row, isRow := arg.(*RowExpr); isRow {
			for _, el := range row.Elems {
				if strings.EqualFold(fieldSelectElemName(el), field) {
					return el, nil
				}
			}
			return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703",
				Message: fmt.Sprintf("column %q not found in data type %s", field, relName)}
		}
	}

	return fieldSelectOnArg(x, arg, ctx)
}

// resolveFieldSelectAfterAggregate is resolveFieldSelect over an aggregate's
// output: `(b).x` on a relation is the qualified column `b.x`, which the
// grouped-output resolution already maps onto its GROUP BY slot; any other
// operand resolves through the aggregate surface first.
func resolveFieldSelectAfterAggregate(x *parser.FieldSelect, agg *aggregateSurface) (Expr, error) {
	if _, ok := fieldSelectRelationName(x.Arg, agg.input); ok {
		if row, err := resolveExpr(x.Arg, agg.input); err == nil {
			if _, isRow := row.(*RowExpr); isRow {
				parts := []string{fieldSelectRelationRef(x.Arg), strings.ToLower(x.Field)}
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
	field := strings.ToLower(x.Field)
	// Anonymous row constructor: fields f1..fN.
	if elems, ok := anonymousRowElems(arg); ok {
		if n, ok := anonymousRecordFieldOrdinal(field); ok && n <= len(elems) {
			return elems[n-1], nil
		}
		return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703",
			Message: fmt.Sprintf("could not identify column %q in record data type", field)}
	}

	typ := exprType(arg)
	if p, isParam := arg.(*ParamRef); isParam && (typ.Name == "" || strings.EqualFold(typ.Name, "unknown")) {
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
				field, catalog.ArgTypeDisplayAlias(strings.ToLower(display)))}
	}
	idx := -1
	for i, f := range fields {
		if strings.EqualFold(f.name, field) {
			idx = i
			break
		}
	}
	if idx < 0 {
		if outRecord {
			return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703",
				Message: fmt.Sprintf("could not identify column %q in record data type", field)}
		}
		return nil, &PlanError{Pos: fieldSelectErrPos(x), Code: "42703",
			Message: fmt.Sprintf("column %q not found in data type %s", field, strings.ToLower(typ.Name))}
	}
	ft := fields[idx].typ

	// A row constructor cast to the composite type: the element, cast to
	// the field's type.
	if c, isCast := arg.(*CastExpr); isCast {
		if elems, ok := anonymousRowElems(c.Operand); ok && idx < len(elems) {
			el := elems[idx]
			return &CastExpr{pos: x.Pos(), Operand: el, TargetType: typeNameWithArray(ft),
				SourceType: exprType(el).Name}, nil
		}
	}

	return &FuncCall{pos: x.Pos(), Name: FieldSelectFuncName, ReturnType: typeNameWithArray(ft),
		Args: []Expr{arg, &IntegerConst{pos: x.Pos(), Value: int64(idx)}, &StringConst{pos: x.Pos(), Value: field}}}, nil
}

// fieldSelectRelationName reports the relation a bare `(b)` / `(b.*)`
// operand names, when it names one in scope and no column of that name
// exists (a column wins, as in transformColumnRef).
func fieldSelectRelationName(arg parser.Expr, ctx *resolveContext) (string, bool) {
	var name string
	switch a := arg.(type) {
	case *parser.ColumnRef:
		if a.Table != "" || a.Schema != "" {
			return "", false
		}
		name = a.Column
	case *parser.StarExpr:
		if a.Table == "" {
			return "", false
		}
		name = a.Table
	default:
		return "", false
	}
	for cur := ctx; cur != nil; cur = cur.parent {
		for _, b := range cur.bindings {
			alias := b.alias
			if alias == "" && b.table != nil {
				alias = b.table.Name
			}
			if !strings.EqualFold(alias, name) {
				continue
			}
			if b.table != nil && b.table.Name != "" {
				return strings.ToLower(b.table.Name), true
			}
			return strings.ToLower(name), true
		}
	}
	return "", false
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
// row type from proallargtypes / proargnames (funcapi.c). The candidate is
// the overload whose input arity matches the call (M0146-0165).
func outParamRecordFields(cat catalog.Catalog, arg Expr) ([]compositeField, bool) {
	fc, ok := arg.(*FuncCall)
	if !ok || cat == nil {
		return nil, false
	}
	rs := cat.Routines()
	if rs == nil {
		return nil, false
	}
	name := parser.ObjectName{Name: fc.Name}
	if dot := strings.LastIndexByte(fc.Name, '.'); dot > 0 {
		name = parser.ObjectName{Schema: fc.Name[:dot], Name: fc.Name[dot+1:]}
	}
	for _, r := range rs.LookupByName(name) {
		var fields []compositeField
		for i, t := range r.ArgTypes {
			mode := "i"
			if i < len(r.ArgModes) && r.ArgModes[i] != "" {
				mode = r.ArgModes[i]
			}
			if mode != "o" && mode != "b" {
				continue
			}
			fname := ""
			if i < len(r.ArgNames) {
				fname = strings.ToLower(r.ArgNames[i])
			}
			fields = append(fields, compositeField{name: fname, typ: t})
		}
		if r.NumInputArgs() == len(fc.Args) && len(fields) > 1 {
			return fields, true
		}
	}
	return nil, false
}

type compositeField struct {
	name string
	typ  catalog.Type
}

// compositeTypeFields lists typ's fields when it is a composite type: a
// CREATE TYPE ... AS (...) type, or a table's row type.
func compositeTypeFields(cat catalog.Catalog, typ catalog.Type) ([]compositeField, bool) {
	if cat == nil || typ.IsArray || typ.Name == "" {
		return nil, false
	}
	name := strings.ToLower(typ.Name)
	if fs := cat.LookupCompositeTypeFields(name); len(fs) > 0 {
		out := make([]compositeField, len(fs))
		for i, f := range fs {
			out[i] = compositeField{name: strings.ToLower(f.Name), typ: compositeFieldType(f.ColType)}
		}
		return out, true
	}
	if tbl, ok := cat.LookupTable(parser.ObjectName{Name: name}); ok && tbl != nil && tbl.View == nil {
		out := make([]compositeField, 0, len(tbl.Columns))
		for _, c := range tbl.Columns {
			out = append(out, compositeField{name: strings.ToLower(c.Name), typ: c.Type})
		}
		return out, true
	}
	return nil, false
}

// compositeFieldType converts a CompositeField.ColType string (parser tokens
// joined by spaces: "integer", "numeric ( 10 , 2 )", "text [ ]") into a
// catalog type: the base name, single-spaced, plus the array flag.
func compositeFieldType(colType string) catalog.Type {
	s := strings.ToLower(strings.TrimSpace(colType))
	isArray := false
	if i := strings.IndexByte(s, '['); i >= 0 {
		isArray = true
		s = s[:i]
	}
	if i := strings.IndexByte(s, '('); i >= 0 {
		s = s[:i]
	}
	// A schema-qualified field type ("public . tst_comp_basic_t", as the
	// parser joins the tokens) names the type by its bare name for the
	// lookups below — the sibling of the executor's
	// compositeFieldBaseTypeName. Without it `((a).a).a` on a nested
	// composite field was 42809 "… which is not a composite type"
	// (subscription/t/002_types.pl, M0149-0046j).
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		s = s[i+1:]
	}
	return catalog.Type{Name: strings.Join(strings.Fields(s), " "), IsArray: isArray}
}

// typeNameWithArray spells t as a cast target name.
func typeNameWithArray(t catalog.Type) string {
	if t.IsArray {
		return t.Name + "[]"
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
