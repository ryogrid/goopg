package executor

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// recordResult is the result of a function that returns record. The column
// definition list of the query says which columns it must have.
type recordResult struct {
	cols   []catalog.Column
	in     *ForeignInput
	from   []catalog.Column // the columns of the query of a SQL function
	single bool             // from is one column that holds the record
	out    *tupleStore

	composite bool // of plpgsqlFrame.returns
}

func (ctx *Context) takeRecordResult() *recordResult {
	if ctx == nil {
		return nil
	}
	rec := ctx.recordResult
	ctx.recordResult = nil
	return rec
}

// callRecordFunction is ExecMakeTableFunctionResult for a function that returns
// record. It adds the rows to out, of which the first n are the result.
func callRecordFunction(ctx *Context, r *catalog.Routine, args []Datum, cols []catalog.Column, pos int, out *tupleStore) (n int, err error) {
	rec := &recordResult{cols: cols, in: newForeignRowInput(ctx, cols), out: out}
	switch {
	case r.OID == 0 && r.Language == "internal":
		if r.ReturnType.Name == "record" && optimizer.IsPopulateRecordFunc(r.Name) && !args[0].IsNull() {
			// The keys are the names of the record's own fields.
			cols = slices.Clone(cols)
			for i := range cols {
				cols[i].Name = fmt.Sprintf("f%d", i+1)
			}
		}
		err = jsonToRecord(ctx, cols, r.Name, args, out.append)
	case r.Language == "c":
		var rows []Row
		if rows, err = evalCFunctionSetof(r, args, ctx); err == nil {
			for _, row := range rows {
				if err = rec.addRow(row); err != nil {
					break
				}
			}
		}
	case r.ReturnsSet && r.Language == "plpgsql":
		ctx.recordResult = rec
		err = evalPLpgSQLFunctionSetof(r, args, ctx, pos, out)
	case r.Language == "plpgsql":
		ctx.recordResult = rec
		_, err = executeStoredRoutine(r, args, ctx, pos)
	default:
		ctx.recordResult = rec
		err = evalSQLFunctionSetof(r, args, ctx, pos, out)
	}
	ctx.recordResult = nil
	if err != nil {
		return 0, err
	}
	if r.ReturnsSet {
		return out.count, nil
	}
	if out.count == 0 {
		err = out.append(make(Row, len(cols)))
	}
	return 1, err
}

// addRow adds a row whose values have the types of the columns or are text.
func (rec *recordResult) addRow(row Row) error {
	if len(row) != len(rec.cols) {
		return recordCountError(len(row), len(rec.cols))
	}
	out := make(Row, len(row))
	for i, d := range row {
		var err error
		if out[i], err = rec.in.Datum(i, d.MaterializeArena()); err != nil {
			return err
		}
	}
	return rec.out.append(out)
}

// recordCountError is the error of tupledesc_match.
func recordCountError(got, want int) error {
	attrs := "attributes"
	if got == 1 {
		attrs = "attribute"
	}
	return &ExecError{Code: "42804", Message: "function return row and query-specified return row do not match",
		Detail: fmt.Sprintf("Returned row contains %d %s, but query expects %d.", got, attrs, want)}
}

// addText adds a record in its text form.
func (rec *recordResult) addText(text string) error {
	fields, nulls, err := parseRecordText(text)
	if err != nil {
		return &ExecError{Code: "22P02", Message: fmt.Sprintf("malformed record literal: \"%s\"", text), Detail: capitalizeDetail(err.Error())}
	}
	if len(fields) != len(rec.cols) {
		return recordCountError(len(fields), len(rec.cols))
	}
	row := make(Row, len(fields))
	for i, f := range fields {
		if !nulls[i] {
			row[i] = NewStringDatum(f)
		}
	}
	return rec.addRow(row)
}

// checkQuery is check_sql_fn_retval: the columns of the last statement must be
// assignable to those of the result, or it has one column that is a record.
func (rec *recordResult) checkQuery(ctx *Context, out optimizer.Schema) error {
	rec.from = columnsOfSchema(out)
	rec.single = isOneRecord(ctx, rec.from)
	if rec.single {
		return nil
	}
	mismatch := func(detail string, args ...any) error {
		return &ExecError{Code: "42P13", Message: "return type mismatch in function declared to return record", Detail: fmt.Sprintf(detail, args...)}
	}
	for i, c := range rec.from {
		if i >= len(rec.cols) {
			return mismatch("Final statement returns too many columns.")
		}
		src, dst := columnTypeOf(ctx, c), columnTypeOf(ctx, rec.cols[i])
		if !src.assignable(ctx, dst) {
			return mismatch("Final statement returns %s instead of %s at column %d.", src.name(ctx, false), dst.name(ctx, false), i+1)
		}
	}
	if len(rec.from) < len(rec.cols) {
		return mismatch("Final statement returns too few columns.")
	}
	return nil
}

// isOneRecord reports a query that gives one column, which is a record.
func isOneRecord(ctx *Context, cols []catalog.Column) bool {
	if len(cols) != 1 || cols[0].Type.IsArray {
		return false
	}
	return isRowType(ctx, cols[0].Type)
}

// isRowType is type_is_rowtype.
func isRowType(ctx *Context, t catalog.Type) bool {
	if strings.EqualFold(t.Name, "record") {
		return true
	}
	_, ok := catalog.CompositeColumns(ctxPlanCatalogBase(ctx), t)
	return ok
}

// makesRecord reports that the columns of the last statement of r make up the
// record that r returns. A function with one output column returns its value.
func makesRecord(ctx *Context, r *catalog.Routine, out optimizer.Schema) bool {
	return routineOutParamCount(r) == 0 && r.ReturnType.Name == "record" && !r.ReturnType.IsArray && !isOneRecord(ctx, columnsOfSchema(out))
}

func (rec *recordResult) addQueryRow(row Row) error {
	if !rec.single {
		row = append(Row(nil), row...)
		for i := range row {
			// The datum does not show that it is a float, which is rounded to even.
			if row[i].IsNull() || !isIntegerTypeName(rec.cols[i].Type.Name) || rec.cols[i].Type.IsArray {
				continue
			}
			round := roundFloatToInt
			switch catalog.TypeNameToOID(rec.from[i].Type.Name) {
			case catalog.OIDFloat4:
				round = roundFloat4ToInt
			case catalog.OIDFloat8:
			default:
				continue
			}
			n, err := round(row[i], 0)
			if err != nil {
				return err
			}
			row[i] = NewIntDatum(n)
		}
		return rec.addRow(row)
	}
	if row[0].IsNull() {
		return rec.out.append(make(Row, len(rec.cols)))
	}
	return rec.addText(row[0].StringValue())
}

// checkRow is convert_tuples_by_position for a row with the columns from.
func (rec *recordResult) checkRow(ctx *Context, from []catalog.Column, msg string) error {
	dropped := func(c catalog.Column) bool { return c.Dropped }
	from, to := slices.DeleteFunc(slices.Clone(from), dropped), slices.DeleteFunc(slices.Clone(rec.cols), dropped)
	for i, c := range to {
		if i >= len(from) {
			break
		}
		src, dst := columnTypeOf(ctx, from[i]), columnTypeOf(ctx, c)
		if src.oid != dst.oid || src.typmod != dst.typmod && dst.typmod >= 0 {
			return &ExecError{Code: "42804", Message: msg, Detail: fmt.Sprintf(
				"Returned type %s does not match expected type %s in column \"%s\" (position %d).", src.name(ctx, true), dst.name(ctx, true), c.Name, i+1)}
		}
	}
	if len(from) != len(to) {
		return &ExecError{Code: "42804", Message: msg, Detail: fmt.Sprintf(
			"Number of returned columns (%d) does not match expected column count (%d).", len(from), len(to))}
	}
	return nil
}

// addValue adds the record that a PL/pgSQL expression has given.
func (rec *recordResult) addValue(ctx *Context, v Datum) error {
	if v.IsNull() {
		return rec.out.append(make(Row, len(rec.cols)))
	}
	return rec.addText(v.StringValue())
}

// checkValue checks a record whose columns are from, nil if they are not known.
func (rec *recordResult) checkValue(ctx *Context, v Datum, from []catalog.Column, msg string) error {
	if from != nil {
		return rec.checkRow(ctx, from, msg)
	}
	if fields, _, err := parseRecordText(v.StringValue()); err == nil && len(fields) != len(rec.cols) {
		return &ExecError{Code: "42804", Message: msg, Detail: fmt.Sprintf(
			"Number of returned columns (%d) does not match expected column count (%d).", len(fields), len(rec.cols))}
	}
	return nil
}

// returnedRow is the value of RETURN and RETURN NEXT in a function that returns rows. done
// is false for other functions.
func (f *plpgsqlFrame) returnedRow(ctx *Context, r *catalog.Routine, e parser.Expr, msg string, failed func(error) error) (_ Datum, done bool, _ error) {
	rec := f.record
	if f.trig != nil || r.ReturnType.IsArray && rec == nil {
		return NullDatum, false, nil
	}
	if rec == nil {
		if r.ReturnType.RowTypeOID == 0 && builtinCell(r.ReturnType.Name) &&
			len(ctxPlanCatalogBase(ctx).LookupCompositeTypeFields(r.ReturnType.Name)) == 0 {
			return NullDatum, false, nil
		}
		if f.returns == nil {
			f.returns = &recordResult{}
			f.returns.cols, f.returns.composite = catalog.CompositeColumns(ctxPlanCatalogBase(ctx), r.ReturnType)
		}
		if rec = f.returns; !rec.composite {
			return NullDatum, false, nil
		}
	}
	nullRow := func() Datum { // what tuplestore_puttuple gets for a NULL
		n := 0
		for _, c := range rec.cols {
			if !c.Dropped {
				n++
			}
		}
		return NewStringDatum("(" + strings.Repeat(",", n-1) + ")")
	}
	v, pe, typ, err := evalPLpgSQLTyped(e, f, ctx)
	if err != nil {
		return NullDatum, true, err
	}
	if pe != nil {
		typ = optimizer.ExprType(pe)
	}
	_, variable := e.(*parser.ColumnRef)
	switch {
	case v.IsNull() && !(variable && r.ReturnsSet && typ.Name != "record"): // the type of a NULL variable counts
		if f.record != nil {
			return NullDatum, true, rec.addValue(ctx, v)
		} else if r.ReturnsSet {
			return nullRow(), true, nil
		}
		return NullDatum, true, nil
	case typ.Name != "" && (typ.IsArray || !isRowType(ctx, typ)):
		return NullDatum, true, &ExecError{Code: "42804", Message: "cannot return non-composite value from function returning composite type"}
	case f.record == nil && !v.IsNull() && typ.Name == r.ReturnType.Name && typ.RowTypeOID == r.ReturnType.RowTypeOID:
		return v, true, nil
	}
	var from []catalog.Column
	if typ.Name != "record" {
		from, _ = catalog.CompositeColumns(ctxPlanCatalogBase(ctx), typ)
	} else {
		from = f.recordTypes(ctx, e)
	}
	if from != nil || !v.IsNull() {
		if err := rec.checkValue(ctx, v, from, msg); err != nil {
			return NullDatum, true, failed(err)
		}
	}
	if f.record != nil {
		err = rec.addValue(ctx, v)
	} else if v.IsNull() {
		v = nullRow()
	}
	return v, true, err
}

// recordTypes are the columns of the record that e gives, nil if e does not show
// them.
func (f *plpgsqlFrame) recordTypes(ctx *Context, e parser.Expr) []catalog.Column {
	switch x := e.(type) {
	case *parser.ColumnRef:
		name, field, ok := f.resolveColumn(x)
		if !ok || field != "" {
			return nil
		}
		var cols []catalog.Column
		for _, c := range f.fieldsOf(name) {
			cols = append(cols, catalog.Column{Name: c.Name, Type: typeFromSpelling(c.ColType)})
		}
		return cols
	case *parser.RowExpr:
		return f.elementTypes(ctx, x.Elems)
	case *parser.FuncCall:
		if x.Name.Schema == "" && strings.EqualFold(x.Name.Name, "row") {
			return f.elementTypes(ctx, x.Args)
		}
	}
	if cols := f.elementTypes(ctx, []parser.Expr{e}); len(cols) == 1 { // a named type shows them
		if out, ok := catalog.CompositeColumns(ctxPlanCatalogBase(ctx), cols[0].Type); ok {
			return slices.DeleteFunc(slices.Clone(out), func(c catalog.Column) bool { return c.Dropped })
		}
	}
	return nil
}

// recordArg is an argument for a parameter of type record. A row constructor is anonymous.
type recordArg struct {
	fields    []catalog.CompositeField
	anonymous bool
}

// setRecordArgs notes the fields of the arguments for the parameters of type record of a
// PL/pgSQL function, since a value does not show them.
func (ctx *Context) setRecordArgs(r *catalog.Routine, args []optimizer.Expr) {
	if r.Language != "plpgsql" {
		return
	}
	types, _ := routineInputParams(r)
	for i, a := range args {
		if i >= len(types) || types[i].Name != "record" || types[i].IsArray {
			continue
		}
		if c, ok := a.(*optimizer.CastExpr); ok && c.TargetType == "record" {
			a = c.Operand
		}
		var cols []catalog.Column
		elems, anonymous := optimizer.AnonymousRow(a)
		if anonymous {
			for j, el := range elems {
				cols = append(cols, catalog.Column{Name: fmt.Sprintf("f%d", j+1), Type: optimizer.ExprType(el)})
			}
		} else {
			cols, _ = catalog.CompositeColumns(ctxPlanCatalogBase(ctx), optimizer.ExprType(a))
		}
		var fields []catalog.CompositeField
		for _, c := range cols {
			if !c.Dropped {
				fields = append(fields, catalog.CompositeField{Name: c.Name, ColType: fieldTypeText(c.Type)})
			}
		}
		if ctx.recordArgs == nil {
			ctx.recordArgs = make([]recordArg, len(args))
		}
		ctx.recordArgs[i] = recordArg{fields: fields, anonymous: anonymous}
	}
}

// parameterVariable is the variable of the input parameter i.
func (f *plpgsqlFrame) parameterVariable(i int, names []string) *plVariable {
	if i < len(names) && names[i] != "" {
		return f.scopes[0].variable(names[i])
	}
	if i < len(f.params) && !routineHasOutParams(f.routine) {
		return f.params[i]
	}
	return nil
}

func (f *plpgsqlFrame) elementTypes(ctx *Context, elems []parser.Expr) []catalog.Column {
	planned := func() []catalog.Column { // what the interpreter does not know
		stmt := &parser.SelectStmt{}
		for _, el := range elems {
			stmt.Targets = append(stmt.Targets, parser.ResTarget{Expr: el})
		}
		bound, err := f.bindSelect(ctx, stmt)
		if err != nil {
			return nil
		}
		plan, err := planNested(ctx, bound)
		if err != nil {
			return nil
		}
		cols := columnsOfSchema(plan.Output())
		for i := range cols {
			cols[i].Name = fmt.Sprintf("f%d", i+1)
		}
		return cols
	}
	cols := make([]catalog.Column, len(elems))
	for i, el := range elems {
		if _, star := el.(*parser.StarExpr); star {
			return planned()
		}
		le, err := lowerPLpgSQLExpr(el, f)
		if err != nil {
			return planned()
		}
		cols[i].Name = fmt.Sprintf("f%d", i+1)
		switch el.(type) {
		case *parser.StringConst, *parser.NullConst:
			cols[i].Type, cols[i].DeclaredTypeName = catalog.Type{Name: "text"}, "unknown"
			continue
		}
		if cols[i].Type = optimizer.ExprType(le); cols[i].Type.Name == "" {
			return planned()
		}
	}
	return cols
}

// typeFromSpelling reads a type name with its modifier and brackets.
func typeFromSpelling(s string) catalog.Type {
	t := catalog.Type{Name: strings.TrimSpace(s)}
	t.Name, t.IsArray = strings.CutSuffix(t.Name, "[]")
	if i, j := strings.IndexByte(t.Name, '('), strings.IndexByte(t.Name, ')'); i > 0 && j > i {
		for _, a := range strings.Split(t.Name[i+1:j], ",") {
			var n int64
			fmt.Sscan(strings.TrimSpace(a), &n)
			t.Args = append(t.Args, n)
		}
		t.Name = strings.TrimSpace(t.Name[:i] + t.Name[j+1:])
	}
	return t
}

func columnsOfSchema(s optimizer.Schema) []catalog.Column {
	cols := make([]catalog.Column, 0, len(s))
	for _, c := range s {
		if !c.Resjunk {
			cols = append(cols, catalog.Column{Name: c.Name, Type: c.Type})
		}
	}
	return cols
}

// columnType is atttypid and atttypmod.
type columnType struct {
	oid    uint32
	typmod int64
}

func columnTypeOf(ctx *Context, c catalog.Column) columnType {
	if c.DeclaredTypeName == "unknown" {
		return columnType{oid: parsefunc.UnknownOID, typmod: -1}
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	if elem, ok := strings.CutSuffix(c.Type.Name, "[]"); ok {
		c.Type.Name, c.Type.IsArray = elem, true
	}
	if c.Type.Name == "unknown" || c.Type.Name == "" {
		c.Type = catalog.Type{Name: "text"}
	}
	if c.DeclaredTypeName == "" {
		c.DeclaredTypeName = c.Type.Name
	}
	tbl := &catalog.Table{DBOid: catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)}
	row := buildUserPGAttributeRow(im, tbl, c)
	return columnType{oid: uint32(row[2].Int), typmod: row[5].Int}
}

func (t columnType) name(ctx *Context, typmod bool) string {
	if typmod {
		return formatTypeWithTypmod(ctx, t.oid, t.typmod)
	}
	return formatTypeWithTypmod(ctx, t.oid, -1)
}

// assignable is can_coerce_type for an assignment, for a value that is no
// literal.
func (t columnType) assignable(ctx *Context, to columnType) bool {
	im, _ := underlyingInMemory(ctx.Catalog)
	base := func(oid uint32) uint32 {
		if im == nil {
			return oid
		}
		for _, d := range im.AllDomains() {
			if d.OID == oid {
				if o := columnTypeOf(ctx, catalog.Column{Type: d.Base}).oid; d.Base.Name != "" {
					return o
				}
			}
		}
		return oid
	}
	from, dst := base(t.oid), base(to.oid)
	if from == dst || to.oid == catalog.OIDText {
		return true
	}
	if ctxt := catalog.BuiltinCastContext(from, dst); ctxt == 'i' || ctxt == 'a' {
		return true
	}
	switch dst {
	case catalog.OIDText, catalog.OIDVarChar, catalog.OIDBpChar, catalog.OIDName:
		return true // through the output and input functions
	}
	if im != nil {
		if c := im.CastByTypes(formatTypeWithTypmod(ctx, from, -1), formatTypeWithTypmod(ctx, dst, -1), ctx.CurrentDatabaseOid); c != nil {
			return c.Context == "i" || c.Context == "a"
		}
	}
	src, sok := strings.CutSuffix(formatTypeWithTypmod(ctx, from, -1), "[]")
	elem, dok := strings.CutSuffix(formatTypeWithTypmod(ctx, dst, -1), "[]")
	if sok && dok {
		return columnTypeOf(ctx, catalog.Column{Type: catalog.Type{Name: src}}).assignable(ctx, columnTypeOf(ctx, catalog.Column{Type: catalog.Type{Name: elem}}))
	}
	return false
}

// resolveColumnDefinition is the type and the collation of a column definition
// (typenameTypeIdAndMod, GetColumnDefCollation).
func resolveColumnDefinition(cat catalog.Catalog, d parser.ColumnDefinition) (catalog.Column, error) {
	c := catalog.Column{Name: d.Name, Type: catalog.Type{Name: d.Type.Name, Args: d.Type.Args, IsArray: d.Type.IsArray}}
	im, sp := sessionTypeScope(cat)
	if im == nil {
		return c, nil
	}
	ctx := &Context{Catalog: im}
	schemas := []string{"public"}
	if sp != nil {
		ctx.CurrentDatabaseOid, schemas = sp.DBOid, sp.TablePath()
	}
	if e := parsefunc.TypeNameError(cat, parser.ObjectName{Schema: d.Type.Schema, Name: d.Type.Name}); e != nil {
		return c, &ExecError{Code: e.Code, Pos: d.Type.Pos(), Message: e.Message}
	}
	if pseudoTypeName(c.Type.Name) {
		return c, &ExecError{Code: "42P16", Message: fmt.Sprintf("column \"%s\" has pseudo-type %s", d.Name, c.Type.Name)}
	}
	var dom *catalog.Domain
	if d.Type.Schema != "" {
		dom, _ = im.LookupDomain(d.Type.Schema+"."+c.Type.Name, ctx.CurrentDatabaseOid)
	} else if !isBuiltinTypeName(c.Type.Name) {
		dom = domainOnSearchPath(im, schemas, ctx.CurrentDatabaseOid, c.Type.Name)
	}
	if dom != nil {
		c.DeclaredTypeName = im.DomainReference(dom)
		if base, ok := im.DomainBaseType(c.DeclaredTypeName, dom.DBOid); ok {
			c.Type = domainColumnType(c.Type, base)
		}
	} else if name := im.ResolveColumnType(c.Type.Name); name != c.Type.Name {
		c.Type.Name, c.DeclaredTypeName = name, c.Type.Name
	}
	if d.Collation != nil {
		if err := checkColumnCollation(ctx, *d.Collation, d.Type, d.CollationPos()); err != nil {
			return c, err
		}
		c.Collation = d.Collation.Name
	}
	return c, nil
}

// pseudoTypeName reports the pseudo-types that CheckAttributeType refuses
// although it accepts record.
func pseudoTypeName(name string) bool {
	switch name {
	case "any", "cstring", "void", "trigger", "event_trigger", "internal", "language_handler", "fdw_handler",
		"table_am_handler", "index_am_handler", "tsm_handler", "unknown", "pg_ddl_command",
		"anymultirange", "anycompatiblemultirange", "anyenum":
		return true
	}
	return isPolymorphicTypeName(name)
}

// jsonValue is a JsValue: a part of a json or jsonb value.
type jsonValue struct {
	binary bool   // jsonb
	raw    string // "" if there is none
}

func (v jsonValue) isNull() bool   { return v.raw == "" || v.raw == "null" }
func (v jsonValue) isString() bool { return v.raw != "" && v.raw[0] == '"' }

// text is the value for an input function: a string without its quotes.
func (v jsonValue) text() string {
	if v.isString() {
		var s string
		if json.Unmarshal([]byte(v.raw), &s) == nil {
			return s
		}
	}
	return v.raw
}

// parts calls f for the elements or the fields of the value, which has been checked.
// raw is the key of a field. encoding/json reads no more than 10000 levels.
func (v jsonValue) parts(f func(raw string, value jsonValue)) {
	g := jsonGetter{s: v.raw}
	start := g.space(0)
	if c := g.at(start); c != '[' && c != '{' {
		return
	}
	g.members(start, func(raw string, i int) (int, bool) {
		end := g.skip(i)
		f(raw, jsonValue{v.binary, g.s[i:end]})
		return end, true
	})
}

func (v jsonValue) elements() (out []jsonValue) {
	v.parts(func(_ string, e jsonValue) { out = append(out, e) })
	return out
}

// fields are those of an object. Of several with one name the last counts.
func (v jsonValue) fields() map[string]jsonValue {
	out := map[string]jsonValue{}
	v.parts(func(raw string, e jsonValue) {
		if raw != "" { // not an array
			out[jsonUnquote(raw)] = e
		}
	})
	return out
}

// jsonToRecord is populate_record_worker and populate_recordset_worker for the
// functions with and without a record argument.
func jsonToRecord(ctx *Context, cols []catalog.Column, fn string, args []Datum, emit func(Row) error) error {
	arg, set := args[0], strings.HasSuffix(fn, "set")
	var base Row
	if optimizer.IsPopulateRecordFunc(fn) {
		arg = args[1]
		var err error
		if base, err = recordRow(newFieldInput(ctx, cols), len(cols), args[0]); err != nil {
			return err
		}
	}
	if arg.IsNull() {
		if base != nil && !set {
			return emit(base)
		}
		return nil
	}
	text := strings.TrimSpace(arg.StringValue())
	v := jsonValue{binary: strings.HasPrefix(fn, "jsonb"), raw: text}
	if l := (&jsonLexer{in: text, lineNo: 1, needEscapes: true}); l.parse() != jsonOK {
		return jsonInputError(ctx, text, true)
	}
	invalid := func(format string) error {
		return &ExecError{Code: "22023", Message: fmt.Sprintf(format, fn)}
	}
	if !set {
		row, err := populateRecord(ctx, cols, v, base)
		if err == nil {
			err = emit(row)
		}
		return err
	}
	switch {
	case v.binary && v.raw[0] != '[':
		return invalid("cannot call %s on a non-array")
	case v.raw[0] == '{':
		return invalid("cannot call %s on an object")
	case v.raw[0] != '[':
		return invalid("cannot call %s on a scalar")
	}
	for _, el := range v.elements() {
		if el.raw[0] != '{' {
			return invalid("argument of %s must be an array of objects")
		}
		row, err := populateRecord(ctx, cols, el, base)
		if err != nil {
			return err
		}
		if err := emit(row); err != nil {
			return err
		}
	}
	return nil
}

// newFieldInput is newForeignRowInput for columns that may be the fields of a composite
// type, whose arrays and domains have their names.
func newFieldInput(ctx *Context, cols []catalog.Column) *ForeignInput {
	im, _ := underlyingInMemory(ctx.Catalog)
	cols = slices.Clone(cols)
	for i := range cols {
		c := &cols[i]
		if elem, ok := strings.CutSuffix(c.Type.Name, "[]"); ok {
			c.Type.Name, c.Type.IsArray = elem, true
		}
		if im == nil || c.DeclaredTypeName != "" || c.Type.IsArray {
			continue
		}
		if base, ok := im.DomainBaseType(c.Type.Name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); ok {
			c.DeclaredTypeName, c.Type = c.Type.Name, domainColumnType(c.Type, base)
		}
	}
	return newForeignRowInput(ctx, cols)
}

// recordRow takes a value of a composite type with n columns apart; nil for NULL.
func recordRow(in *ForeignInput, n int, d Datum) (Row, error) {
	if d.IsNull() {
		return nil, nil
	}
	fields, nulls, err := parseRecordText(d.StringValue())
	if err != nil {
		return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("malformed record literal: \"%s\"", d.StringValue()), Detail: capitalizeDetail(err.Error())}
	}
	if len(fields) != n {
		return nil, recordCountError(len(fields), n)
	}
	row := make(Row, n)
	for i, f := range fields {
		if !nulls[i] {
			if row[i], err = in.Value(i, []byte(f)); err != nil {
				return nil, err
			}
		}
	}
	return row, nil
}

// evalPopulateRecord is json[b]_populate_record as an expression.
func evalPopulateRecord(name string, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		var err error
		if args[i], err = evalExprSlot(a, slot, ctx); err != nil {
			return NullDatum, err
		}
	}
	rows, err := populateRecordValues(ctx, name, x.Args[0], args)
	if err != nil || len(rows) == 0 {
		return NullDatum, err
	}
	return rows[0], nil
}

// populateRecordValues are the records that a call of name outside of FROM gives.
func populateRecordValues(ctx *Context, name string, arg optimizer.Expr, args []Datum) ([]Datum, error) {
	cols, err := optimizer.PopulateRecordColumns(ctx.Catalog, name, arg)
	if err != nil {
		return nil, err
	}
	if cols == nil {
		return nil, undeterminedRowType(name)
	}
	var out []Datum
	err = jsonToRecord(ctx, cols, name, args, func(row Row) error {
		out = append(out, NewStringDatum(rowToCompositeText(ctx, cols, row)))
		return nil
	})
	return out, err
}

func undeterminedRowType(name string) error {
	return &ExecError{Code: "0A000", Message: "could not determine row type for result of " + name,
		Hint: "Provide a non-null record argument, or call the function in the FROM clause using a column definition list."}
}

// populateRecord is populate_composite and populate_record. base has the values of the
// columns that the object lacks.
func populateRecord(ctx *Context, cols []catalog.Column, v jsonValue, base Row) (Row, error) {
	switch v.raw[0] {
	case '{':
	case '[':
		return nil, &ExecError{Code: "22023", Message: "cannot call populate_composite on an array"}
	default:
		return nil, &ExecError{Code: "22023", Message: "cannot call populate_composite on a scalar"}
	}
	fields := v.fields()
	row := make(Row, len(cols))
	copy(row, base)
	in := newFieldInput(ctx, cols)
	for i, c := range cols {
		if _, found := fields[c.Name]; base != nil && !found {
			continue
		}
		text, err := populateField(ctx, c.Type, c.Name, fields[c.Name], row[i])
		if err != nil {
			return nil, err
		}
		if row[i], err = in.Value(i, text); err != nil {
			return nil, err
		}
	}
	return row, nil
}

// populateField is populate_record_field. It gives the text for the input
// function of typ, nil for NULL. base is the value that a composite type completes.
func populateField(ctx *Context, typ catalog.Type, key string, v jsonValue, base Datum) ([]byte, error) {
	if v.isNull() {
		return nil, nil
	}
	if elem, ok := strings.CutSuffix(typ.Name, "[]"); ok {
		typ.Name, typ.IsArray = elem, true
	}
	if !v.isString() {
		if typ.IsArray {
			return populateArray(ctx, typ, key, v)
		}
		if fields, ok := compositeCastTarget(ctx, columnTypeName(ctx, typ)); ok {
			baseRow, err := recordRow(newFieldInput(ctx, fields), len(fields), base)
			if err != nil {
				return nil, err
			}
			row, err := populateRecord(ctx, fields, v, baseRow)
			if err != nil {
				return nil, err
			}
			return []byte(rowToCompositeText(ctx, fields, row)), nil
		}
	}
	if name := typ.Name; !typ.IsArray && (name == "json" || name == "jsonb") {
		return []byte(v.raw), nil
	}
	return []byte(v.text()), nil
}

// populateArray is populate_array. The first element of each level that is no
// array gives the number of dimensions.
func populateArray(ctx *Context, typ catalog.Type, key string, v jsonValue) ([]byte, error) {
	elemType := typ
	elemType.IsArray = false
	var ndims int
	var dims, sizes []int
	expected := func(ndim int) error {
		e := &ExecError{Code: "22P02", Message: "expected JSON array"}
		at := ""
		for _, s := range sizes[:min(ndim, len(sizes))] {
			at += fmt.Sprintf("[%d]", s)
		}
		switch {
		case at == "" && key != "":
			e.Hint = fmt.Sprintf("See the value of key \"%s\".", key)
		case at != "" && key != "":
			e.Hint = fmt.Sprintf("See the array element %s of key \"%s\".", at, key)
		case at != "":
			e.Hint = fmt.Sprintf("See the array element %s.", at)
		}
		return e
	}
	delim := string(array.ElemDelim(elemType.Name))
	var fill func(v jsonValue, ndim int) (string, error)
	fill = func(v jsonValue, ndim int) (string, error) {
		if v.raw[0] != '[' {
			return "", expected(ndim - 1)
		}
		elems := v.elements()
		if ndims == 0 && (len(elems) == 0 || elems[0].raw[0] != '[') {
			ndims = ndim
			dims, sizes = make([]int, ndim), make([]int, ndim)
			for i := range dims {
				dims[i] = -1
			}
		}
		parts := make([]string, len(elems))
		for i, el := range elems {
			if ndims > 0 && ndim >= ndims {
				text, err := populateField(ctx, elemType, "", el, NullDatum)
				if err != nil {
					return "", err
				}
				if parts[i] = "NULL"; text != nil {
					parts[i] = quoteArrayTextElem(string(text))
				}
				sizes[ndim-1]++
				continue
			}
			var err error
			if parts[i], err = fill(el, ndim+1); err != nil {
				return "", err
			}
			if n := sizes[ndim]; dims[ndim] == -1 {
				dims[ndim] = n
			} else if dims[ndim] != n {
				return "", &ExecError{Code: "22P02", Message: "malformed JSON array",
					Detail: "Multidimensional arrays must have sub-arrays with matching dimensions."}
			}
			sizes[ndim] = 0
			sizes[ndim-1]++
		}
		return "{" + strings.Join(parts, delim) + "}", nil
	}
	text, err := fill(v, 1)
	if err != nil {
		return nil, err
	}
	if ndims > array.MaxDim {
		return nil, &ExecError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (%d)", ndims, array.MaxDim)}
	}
	for i := 1; i < ndims; i++ {
		if dims[i] == 0 {
			text = "{}"
		}
	}
	return []byte(text), nil
}
