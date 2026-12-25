package postmaster

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/rexpr"
)

// A parameter whose type the Parse message leaves open gets the type of its
// first use (parse_param.c). Parse analyses the statement once to learn these
// types; from then on it is a statement whose client declared them, so the
// value goes through the input function of its type at Bind and Execute.

// paramDeducer is the optimizer.ParamTyper of one Parse message.
type paramDeducer struct {
	cat   catalog.Catalog
	dbOid uint32
	rcat  *rexpr.Catalog
	types map[int]uint32 // a domain by its own OID
	// branches are the right sides of set operations.
	branches map[*parser.SelectStmt]bool
}

func (d *paramDeducer) ParamType(n int) (catalog.Type, bool) {
	oid, ok := d.types[n]
	if !ok {
		return catalog.Type{}, false
	}
	// A domain's value is read as the base type here; its constraints are
	// checked when it is assigned.
	if base, domain := d.rcat.IsDomain(oid); domain {
		oid = base
	}
	return typeFromOID(d.cat, oid)
}

func (d *paramDeducer) oidOf(t catalog.Type) uint32 {
	if t.Name == "" || t.Name == optimizer.UnknownTypeName || d.rcat.TypeOID(t) == 0 {
		return 0
	}
	return wireTypeOID(d.cat, d.dbOid, t)
}

func (d *paramDeducer) Deduce(e optimizer.Expr) {
	scope := &rexpr.Scope{Catalog: d.rcat, JoinScope: true, ParamTypes: d.types, Outer: func(e optimizer.Expr) (rexpr.Base, bool) {
		oid := d.oidOf(optimizer.ExprType(e))
		return rexpr.Base{TypeOID: oid, TypeMod: -1}, oid != 0
	}}
	scope.Resolve(e)
}

func (d *paramDeducer) Settle(n int, t catalog.Type) { d.settle(n, d.oidOf(t)) }

func (d *paramDeducer) settle(n int, oid uint32) {
	if _, known := d.types[n]; known || oid == 0 {
		return
	}
	d.types[n] = oid
	if _, ok := d.ParamType(n); !ok {
		delete(d.types, n)
	}
}

// settleExpr settles e if it is a parameter without an operator around it.
func (d *paramDeducer) settleExpr(e parser.Expr, oid uint32) {
	if p, ok := e.(*parser.ParamRef); ok {
		d.settle(p.Number, oid)
	}
}

func (d *paramDeducer) columnOID(tbl *catalog.Table, i int) uint32 {
	oid, _, _, ok := executor.ColumnTypeIdentity(d.cat, tbl, tbl.Columns[i])
	if !ok {
		return 0
	}
	return oid
}

func (d *paramDeducer) assigned(tbl *catalog.Table, to parser.AssignTarget, e parser.Expr) {
	if col, ok := d.cat.LookupColumn(tbl, to.Column); ok {
		d.settleExpr(e, d.targetOID(tbl, col.Ordinal, to.Path))
	}
}

// targetOID is the type of the part of column i at path.
func (d *paramDeducer) targetOID(tbl *catalog.Table, i int, path []parser.Indirection) uint32 {
	if path == nil {
		return d.columnOID(tbl, i)
	}
	return optimizer.AssignedType(d.cat, tbl, i, path)
}

// insertColumns lists the target columns of an INSERT by position.
func insertColumns(cat catalog.Catalog, tbl *catalog.Table, names []string) []int {
	var out []int
	for _, name := range names {
		i := -1
		if col, ok := cat.LookupColumn(tbl, name); ok {
			i = col.Ordinal
		}
		out = append(out, i)
	}
	if len(names) == 0 {
		for i, c := range tbl.Columns {
			if !c.Dropped {
				out = append(out, i)
			}
		}
	}
	return out
}

func (d *paramDeducer) table(r parser.RangeVar) *catalog.Table {
	tbl, _ := d.cat.LookupTable(parser.ObjectName{Schema: r.Schema, Name: r.Name})
	return tbl
}

// inserted settles the values an INSERT gives to columns, before anything else
// of the statement is looked at.
func (d *paramDeducer) inserted(tbl *catalog.Table, names []string, paths [][]parser.Indirection, row []parser.Expr) {
	for i, c := range insertColumns(d.cat, tbl, names) {
		if i < len(row) && c >= 0 {
			var path []parser.Indirection
			if i < len(paths) {
				path = paths[i]
			}
			d.settleExpr(row[i], d.targetOID(tbl, c, path))
		}
	}
}

func (d *paramDeducer) updated(tbl *catalog.Table, set []parser.UpdateAssign) {
	for _, a := range set {
		row, isRow := a.Expr.(*parser.RowExpr)
		targets := a.Targets()
		for i, t := range targets {
			switch {
			case len(a.Columns) == 0:
				d.assigned(tbl, t, a.Expr)
			case isRow && len(row.Elems) == len(targets):
				d.assigned(tbl, t, row.Elems[i])
			}
		}
	}
}

// targets settles what is left in a target list (resolveTargetListUnknowns).
func (d *paramDeducer) targets(list []parser.ResTarget) {
	for _, t := range list {
		d.settleExpr(t.Expr, catalog.OIDText)
	}
}

// common settles the parameters among es, the values of one column of VALUES. The types of literals decide; with any other
// expression among them the parameter stays open.
func (d *paramDeducer) common(es []parser.Expr) {
	oid := uint32(catalog.OIDText)
	for _, e := range es {
		switch e.(type) {
		case *parser.ParamRef, *parser.StringConst, *parser.NullConst:
		case *parser.IntegerConst:
			if oid == catalog.OIDText {
				oid = 23
			}
		case *parser.NumericConst:
			oid = 1700
		default:
			return
		}
	}
	for _, e := range es {
		d.settleExpr(e, oid)
	}
}

// columns turns rows into columns, if they agree in length.
func columns(rows [][]parser.Expr) [][]parser.Expr {
	if len(rows) == 0 {
		return nil
	}
	out := make([][]parser.Expr, len(rows[0]))
	for _, r := range rows {
		if len(r) != len(out) {
			return nil
		}
		for i, e := range r {
			out[i] = append(out[i], e)
		}
	}
	return out
}

// walkStmts calls visit for every statement and join in v.
func walkStmts(v reflect.Value, visit func(any)) {
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface:
		if v.IsNil() {
			return
		}
		if v.Kind() == reflect.Ptr {
			switch x := v.Interface().(type) {
			case *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt, *parser.SelectStmt:
				visit(x)
			}
		}
		walkStmts(v.Elem(), visit)
	case reflect.Struct:
		if j, ok := v.Interface().(parser.JoinExpr); ok {
			visit(j)
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				walkStmts(v.Field(i), visit)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			walkStmts(v.Index(i), visit)
		}
	}
}

// before settles the parameters that stand alone as a value to insert.
func (d *paramDeducer) before(node any) {
	x, ok := node.(*parser.InsertStmt)
	if !ok {
		return
	}
	tbl := d.table(x.Target)
	if tbl == nil {
		return
	}
	for _, row := range x.Rows {
		d.inserted(tbl, x.Columns, x.ColumnPaths, row)
	}
	if x.Select != nil {
		var row []parser.Expr
		for _, t := range x.Select.Targets {
			if _, star := t.Expr.(*parser.StarExpr); star {
				break
			}
			row = append(row, t.Expr)
		}
		d.inserted(tbl, x.Columns, x.ColumnPaths, row)
	}
}

// after settles the parameters that stand alone elsewhere.
func (d *paramDeducer) after(node any) {
	const oidBool, oidInt8 = 16, 20
	switch x := node.(type) {
	case parser.JoinExpr:
		d.settleExpr(x.On, oidBool)
	case *parser.SelectStmt:
		d.settleExpr(x.Where, oidBool)
		d.settleExpr(x.Having, oidBool)
		d.settleExpr(x.Limit, oidInt8)
		d.settleExpr(x.Offset, oidInt8)
		if x.SetOp == nil && !d.branches[x] { // the planner settles those of a set operation
			d.targets(x.Targets)
		}
		for _, c := range columns(x.ValuesRows) {
			d.common(c)
		}
	case *parser.InsertStmt:
		if tbl := d.table(x.Target); tbl != nil && x.OnConflict != nil {
			d.updated(tbl, x.OnConflict.UpdateSet)
			d.settleExpr(x.OnConflict.UpdateWhere, oidBool)
		}
		d.targets(x.Returning)
	case *parser.UpdateStmt:
		d.settleExpr(x.Where, oidBool)
		if tbl := d.table(x.Target); tbl != nil {
			d.updated(tbl, x.Set)
		}
		d.targets(x.Returning)
	case *parser.DeleteStmt:
		d.settleExpr(x.Where, oidBool)
		d.targets(x.Returning)
	case *parser.MergeStmt:
		d.settleExpr(x.On, oidBool)
		tbl := d.table(x.Target)
		for _, c := range x.Clauses {
			d.settleExpr(c.Condition, oidBool)
			if tbl != nil {
				d.updated(tbl, c.UpdateAssigns)
				d.inserted(tbl, c.InsertColumns, c.InsertColumnPaths, c.InsertValues)
			}
		}
		d.targets(x.Returning)
	}
}

// deduceParamTypes plans stmt, one that has parameters without a declared type,
// and returns the declared and the deduced types, and the OIDs of the latter. The error is the planner's.
func deduceParamTypes(stmt parser.Stmt, cat catalog.Catalog, dbOid uint32, declared []catalog.Type, nparams int, settings optimizer.PlannerSettings) ([]catalog.Type, []uint32, error) {
	planCat := withParamTypes(cat, make([]catalog.Type, nparams)).(*catalog.SearchPathCatalog)
	copy(planCat.ParamTypes, declared)
	d := &paramDeducer{cat: cat, dbOid: dbOid, rcat: rexpr.NewCatalog(cat), types: map[int]uint32{}}
	for i, t := range planCat.ParamTypes {
		if t.Name != "" {
			d.types[i+1] = d.oidOf(t)
		}
	}
	planCat.ParamTyper = d
	// Planning rewrites the tree, so what is to be settled is listed first.
	var nodes []any
	walkStmts(reflect.ValueOf(stmt), func(n any) { nodes = append(nodes, n) })
	for _, n := range nodes {
		d.before(n)
	}
	later := &paramDeducer{cat: d.cat, dbOid: dbOid, rcat: d.rcat, types: map[int]uint32{}, branches: map[*parser.SelectStmt]bool{}}
	for _, n := range nodes {
		if x, ok := n.(*parser.SelectStmt); ok && x.SetOp != nil {
			later.branches[x.SetOp.Right] = true
		}
	}
	for i := len(nodes) - 1; i >= 0; i-- {
		later.after(nodes[i])
	}
	_, err := planForSchema(stmt, planCat, settings)
	for n, oid := range later.types {
		d.settle(n, oid)
	}
	out, oids := make([]catalog.Type, nparams), make([]uint32, nparams)
	copy(out, declared)
	for i := range out {
		if out[i].Name == "" {
			out[i], _ = d.ParamType(i + 1)
			oids[i] = d.types[i+1]
		}
	}
	return out, oids, err
}

// analyzableStmt is the query in stmt that parse analysis looks into.
func analyzableStmt(stmt parser.Stmt) parser.Stmt {
	switch x := stmt.(type) {
	case *parser.SelectStmt, *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt:
		return stmt
	case *parser.ExplainStmt:
		return analyzableStmt(x.Inner)
	case *parser.DeclareCursorStmt:
		return analyzableStmt(x.Query)
	}
	return nil
}

// analyzedStmt is what Parse finds out about a statement.
type analyzedStmt struct {
	types    []catalog.Type
	oids     []uint32 // of the types that were not declared
	noResult bool
	// paramRows reports the VALUES of firstRowOnly.
	paramRows bool
	casts    map[int]string // castParamTypes, nil if unknown
	tree     parser.Stmt // if it is still as the parser made it
}

// returnsNothing reports a statement without a result set: ChoosePortalStrategy
// makes it a PORTAL_MULTI_QUERY, whatever its rules are, or DECLARE CURSOR.
func returnsNothing(stmt parser.Stmt) bool {
	switch x := stmt.(type) {
	case *parser.DeclareCursorStmt:
		return true
	case *parser.InsertStmt:
		return len(x.Returning) == 0
	case *parser.UpdateStmt:
		return len(x.Returning) == 0
	case *parser.DeleteStmt:
		return len(x.Returning) == 0
	case *parser.MergeStmt:
		return len(x.Returning) == 0
	}
	return false
}

const maxBindParams = 65535

// firstRowOnly returns stmt with the first of its rows, if this row says all
// there is to know: the values are parameters of their own or DEFAULT, and the rows
// differ in the numbers only. A bulk INSERT of a foreign table is of this form.
func firstRowOnly(stmt parser.Stmt) (*parser.InsertStmt, bool) {
	x, ok := stmt.(*parser.InsertStmt)
	if !ok || x.With != nil || x.Select != nil || x.OnConflict != nil || len(x.Returning) > 0 || len(x.Rows) == 0 {
		return nil, false
	}
	if slices.ContainsFunc(x.ColumnPaths, func(p []parser.Indirection) bool { return len(p) > 0 }) {
		return nil, false
	}
	var seen []bool // by number
	for _, row := range x.Rows {
		if len(row) != len(x.Rows[0]) {
			return nil, false
		}
		for i, e := range row {
			switch v := e.(type) {
			case *parser.ParamRef:
				if _, same := x.Rows[0][i].(*parser.ParamRef); !same || v.Number < 1 || v.Number > maxBindParams {
					return nil, false
				}
				if n := v.Number + 1 - len(seen); n > 0 {
					seen = append(seen, make([]bool, n+len(seen))...)
				}
				if seen[v.Number] {
					return nil, false
				}
				seen[v.Number] = true
			case *parser.DefaultMarker:
				if _, same := x.Rows[0][i].(*parser.DefaultMarker); !same {
					return nil, false
				}
			default:
				return nil, false
			}
		}
	}
	first := *x
	first.Columns, first.ColumnPos = slices.Clone(x.Columns), slices.Clone(x.ColumnPos)
	first.Rows = [][]parser.Expr{slices.Clone(x.Rows[0])}
	return &first, true
}

// rowParamTypes gives the parameters of the other rows of x the types of those of
// the first.
func rowParamTypes(x *parser.InsertStmt, types []catalog.Type, oids []uint32) {
	for i, e := range x.Rows[0] {
		p, ok := e.(*parser.ParamRef)
		if !ok {
			continue
		}
		for _, row := range x.Rows[1:] {
			n := row[i].(*parser.ParamRef).Number
			types[n-1], oids[n-1] = types[p.Number-1], oids[p.Number-1]
		}
	}
}

// statementCache keeps what was found out about a statement, as an unnamed one is
// parsed for every execution. DDL empties it together with the plan cache.
type statementCache[V any] struct {
	m atomic.Pointer[sync.Map]
	n atomic.Int64
}

const statementCacheMax = 4096

func (c *statementCache[V]) get(key string) (v V, ok bool) {
	if m := c.m.Load(); m != nil {
		if e, found := m.Load(key); found {
			return e.(V), true
		}
	}
	return v, false
}

func (c *statementCache[V]) put(key string, v V) {
	m := c.m.Load()
	if m == nil || c.n.Add(1) > statementCacheMax {
		m = &sync.Map{}
		c.m.Store(m)
		c.n.Store(1)
	}
	m.Store(key, v)
}

func (c *statementCache[V]) clear() { c.m.Store(nil) }

// openParams reports whether one of n parameters has no declared type.
func openParams(declared []catalog.Type, n int) bool {
	for i := 0; i < n; i++ {
		if i >= len(declared) || declared[i].Name == "" {
			return true
		}
	}
	return false
}

// paramTypeOIDs is what ParameterDescription reports.
func paramTypeOIDs(declared, deduced []uint32, n int) []uint32 {
	out := make([]uint32, n)
	copy(out, deduced)
	for i, oid := range declared {
		if oid != 0 && oid != 705 {
			out[i] = oid
		}
	}
	return out
}

// datum is the value the statement sees: the text after the input function of
// the parameter's type.
func (p boundParam) datum(ectx *executor.Context) (executor.Datum, error) {
	if p.IsNull {
		return executor.NullDatum, nil
	}
	if p.Received {
		return p.Datum, nil
	}
	if p.Type.Name == "" {
		// Its use says nothing about its type. As an integer it still meets
		// integers, provided that this keeps the text.
		if v, err := strconv.ParseInt(p.Text, 10, 64); err == nil && strconv.FormatInt(v, 10) == p.Text {
			return executor.NewIntDatum(v), nil
		}
		return executor.NewStringDatum(p.Text), nil
	}
	if !p.Type.IsArray {
		switch p.Type.Name {
		case "text", "varchar":
			return executor.NewStringDatum(p.Text), nil
		case "int4":
			if v, err := strconv.ParseInt(p.Text, 10, 32); err == nil {
				return executor.NewIntDatum(v), nil
			}
		case "int8":
			if v, err := strconv.ParseInt(p.Text, 10, 64); err == nil {
				return executor.NewIntDatum(v), nil
			}
		}
	}
	name := p.Type.Name
	if p.Type.IsArray {
		name += "[]"
	}
	return executor.CoerceParamToDeclaredType(executor.NewStringDatum(p.Text), name, ectx)
}

// bindDatums are the bound values as their types' input functions give them.
func bindDatums(ectx *executor.Context, params []boundParam) ([]executor.Datum, *extendedQueryError) {
	out := make([]executor.Datum, len(params))
	for i, p := range params {
		d, err := p.datum(ectx)
		if err != nil {
			return nil, newExtendedQueryError(err)
		}
		out[i] = d
	}
	return out, nil
}

// prepareParamTypes gives the n parameters of a PREPARE that has no type for them the
// types of their first use; nil if all types are declared or the statement is not
// analysed here.
func prepareParamTypes(ps *parser.PrepareStmt, n int, cat catalog.Catalog, dbOid uint32, declared []string, settings optimizer.PlannerSettings) ([]catalog.Type, error) {
	have := declaredParamTypes(declared) // one declared as unknown has no name here
	open := n > len(have) || slices.ContainsFunc(have, func(t catalog.Type) bool { return t.Name == "" })
	if !open || cat == nil || analyzableStmt(ps.Query) == nil {
		return nil, nil
	}
	types, _, err := deduceParamTypes(ps.Query, cat, dbOid, have, max(n, len(have)), settings)
	if pe := (*optimizer.PlanError)(nil); errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "42") || optimizer.IsSetPlacementError(pe)) {
		return nil, err
	} else if err != nil {
		return nil, nil
	}
	for i, t := range types {
		if t.Name == "" {
			return nil, &optimizer.PlanError{Code: "42P18", Message: fmt.Sprintf("could not determine data type of parameter $%d", i+1)}
		}
	}
	return types, nil
}

// analysisErrorCode says that parse analysis raises the error, not the evaluation
// of constants, which PREPARE does not do: 22P02 and 22007 come from literals, those
// of VALUES are not marked for optimizer.IsLiteralError.
func analysisErrorCode(code string) bool {
	return strings.HasPrefix(code, "42") || code == "22P02" || code == "22007"
}
