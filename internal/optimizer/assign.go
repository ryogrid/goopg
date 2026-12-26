package optimizer

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// EvalAssignedConst computes a cast to a column whose operand is a constant, but not
// the constraints of a domain, to raise its error while the statement is planned. The
// executor sets it.
var EvalAssignedConst func(cat catalog.Catalog, x *CastExpr) error

// assigner coerces values to the columns of a table (transformAssignedExpr).
type assigner struct {
	cat catalog.Catalog
	tbl *catalog.Table
	c   *parsefunc.Catalog
	// uncertain lists the columns that got a value of a type that goopg does not
	// know. The executor converts it, and checks it if the column is a domain's.
	uncertain []int
	gaveUp    bool
	// parts has the values so far of the columns that got values for parts of them.
	parts map[int]Expr
	// params has, by column, what became of the last parameter assigned to it: a
	// bulk INSERT has as many as rows for each.
	params []assignedParam
}

// assignedParam says how a parameter of type typ is assigned: with cast, or as it is
// if that is nil.
type assignedParam struct {
	known bool
	typ   catalog.Type
	cast  *CastExpr
}

func (p *assignedParam) of(x *ParamRef) (Expr, bool) {
	if !p.known || p.typ.Name != x.Type.Name || p.typ.IsArray != x.Type.IsArray || p.typ.RowTypeOID != x.Type.RowTypeOID || !slices.Equal(p.typ.Args, x.Type.Args) {
		return nil, false
	}
	if p.cast == nil {
		return x, true
	}
	c := *p.cast
	c.Operand = x
	return &c, true
}

func newAssigner(cat catalog.Catalog, tbl *catalog.Table) *assigner {
	return &assigner{cat: cat, tbl: tbl, c: parsefunc.NewCatalog(cat)}
}

// assign returns e as a value of column ord.
func (a *assigner) assign(ord int, e Expr) (Expr, error) {
	return a.assignFrom(ord, e, 0, true)
}

// assignFrom is assign for an expression of type from, or of the one it says if from
// is 0. sure is false if that can be wrong.
func (a *assigner) assignFrom(ord int, e Expr, from uint32, sure bool) (Expr, error) {
	col := &a.tbl.Columns[ord]
	if col.GeneratedExpr != "" {
		return e, nil // DEFAULT, and the executor computes it
	}
	param, isParam := e.(*ParamRef)
	if isParam = isParam && from == 0 && sure && param.Type.Name != UnknownTypeName && param.Type.Name != ""; isParam {
		if a.params == nil {
			a.params = make([]assignedParam, len(a.tbl.Columns))
		}
		if out, ok := a.params[ord].of(param); ok {
			return out, nil
		}
	}
	a.gaveUp = false
	out, err := a.assignTo(col, e, from, sure)
	gaveUp := a.gaveUp
	if a.gaveUp && !slices.Contains(a.uncertain, ord) {
		a.uncertain = append(a.uncertain, ord)
	}
	if err == nil {
		out, err = foldValue(out, a.cat)
	}
	if isParam && err == nil && !gaveUp {
		if c, ok := out.(*CastExpr); ok && c.Operand == e {
			a.params[ord] = assignedParam{true, param.Type, c}
		} else if out == e {
			a.params[ord] = assignedParam{true, param.Type, nil}
		}
	}
	return out, err
}

// CheckDefault is what cookDefault does with the resolved default e of col: it has to
// have an assignment cast to the type of the column.
func CheckDefault(cat catalog.Catalog, e Expr, col *catalog.Column) error {
	if col.Type.Name == "" {
		return nil
	}
	if openLiteral(e) != nil { // the length is applied when the default is used
		t := newLiteralTyper(cat)
		if col.Type.Name == "interval" && !col.Type.IsArray && len(col.Type.Args) > 0 { // interval_in reads '3 4' by the fields
			t.typmod = int64(catalog.AttTypmodForOID(parsefunc.IntervalOID, col.Type.Args))
		}
		return t.coerce(&e, t.c.TypeOID(col.Type))
	}
	_, err := newAssigner(cat, &catalog.Table{}).assignTo(col, e, 0, true)
	var pe *PlanError
	if errors.As(err, &pe) && pe.Code == "42804" {
		out := *pe
		out.Pos, out.Message = 0, strings.Replace(pe.Message, " but expression is", " but default expression is", 1)
		return &out
	}
	return err
}

// assignTo is assignFrom for a column that need not be in the table.
func (a *assigner) assignTo(col *catalog.Column, e Expr, from uint32, sure bool) (out Expr, err error) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			out, err = e, nil
			a.gaveUp = true
		}
	}()
	c := a.c
	target, _ := columnDomainTypeOID(a.cat, a.tbl, *col)
	domain := target != 0
	if !domain {
		if target = c.TypeOID(col.Type); target == 0 {
			parsefunc.Fail("type of column " + col.Name)
		}
	}
	t := argTyper{c}
	row, isRow := e.(*RowExpr)
	call, isCall := e.(*FuncCall)
	if isRow = isRow && row.RowTypeOID == 0 || isCall && call.Name == "row"; isRow {
		from = parsefunc.RecordOID
	}
	if from == 0 {
		from = t.typeOf(e)
	}
	if n, ok := e.(*NullConst); ok && !domain {
		return &NullConst{pos: n.pos, Type: catalog.Type{Name: c.GoopgTypeName(target)}}, nil
	}
	if isCall && !isRow && t.expr(call) == 0 && call.ReturnType == "" {
		sure = false // the type is a guess
	}
	if _, literal := e.(*StringConst); literal && from == parsefunc.UnknownOID && target == parsefunc.TextOID {
		return e, nil
	}
	if from == target && !a.changesLength(target, col, e) {
		return e, nil
	}
	if !c.CanCoerceType([]uint32{from}, []uint32{target}, parsefunc.CoerceAssignment) {
		if !sure || isCall && !isRow && from == parsefunc.RecordOID || c.CastsUncertain() {
			a.gaveUp = true
			return e, nil
		}
		return nil, &PlanError{Pos: exprStartPos(e), Code: "42804",
			Message: fmt.Sprintf("column \"%s\" is of type %s but expression is of type %s", col.Name, c.FormatTypeBE(target), c.FormatTypeBE(from)),
			Hint:    "You will need to rewrite or cast the expression."}
	}
	x := &CastExpr{Operand: e, TargetType: c.GoopgTypeName(target), SourceType: exprType(e).Name, Assigned: col}
	if isRow {
		typ := col.Type
		if domain {
			base, _ := c.IsDomain(target)
			typ = catalog.Type{Name: c.GoopgTypeName(base)}
		}
		row, err := castRecordTo(a.cat, x, typ)
		if err != nil {
			return nil, err
		}
		x = row.(*CastExpr)
	}
	if c.HasUserCasts() {
		if _, _, user := c.UserCastPathway(target, from, parsefunc.CoerceAssignment); user {
			return ApplyCast(a.cat, c, x, parsefunc.CoerceAssignment)
		}
	}
	if from == parsefunc.UnknownOID {
		x.pos, x.SourceType = e.Pos(), UnknownTypeName
		if err := checkConstant(a.cat, e, x.TargetType); err != nil {
			return nil, err
		}
	}
	if a.foldable(from, target, e) && EvalAssignedConst != nil {
		if err := EvalAssignedConst(a.cat, x); err != nil {
			return nil, err
		}
	}
	return x, nil
}

// changesLength tells whether e needs the length coercion of the column.
func (a *assigner) changesLength(target uint32, col *catalog.Column, e Expr) bool {
	typmod := a.c.ColumnTypmod(target, col.Type.Args)
	if typmod < 0 {
		return false
	}
	_, outer := e.(*OuterColumnRef)
	if _, ok := e.(*ColumnRef); !ok && !outer {
		return true
	}
	return a.c.ColumnTypmod(target, exprType(e).Args) != typmod
}

// foldable tells whether PostgreSQL computes the cast of e while planning: it is a
// literal without a type, whose input function runs at once, or the cast of a
// constant that does not depend on settings.
func (a *assigner) foldable(from, target uint32, e Expr) bool {
	if _, param := e.(*ParamRef); param {
		return false
	}
	if strings.HasPrefix(a.c.FormatTypeBE(target), "reg") {
		return false // needs the catalogs of the session
	}
	if from == parsefunc.UnknownOID {
		_, literal := e.(*StringConst)
		return literal
	}
	if u, ok := e.(*UnaryOp); ok && u.Op == parser.OpUnaryNeg {
		e = u.Operand
	}
	_, integer := e.(*IntegerConst)
	_, numeric := e.(*NumericConst)
	if _, boolean := e.(*BooleanConst); !integer && !numeric && !boolean {
		return false
	}
	path, fn := a.c.FindCoercionPathway(target, from, parsefunc.CoerceAssignment)
	if path == parsefunc.PathFunc {
		p := a.c.Proc(fn)
		return p != nil && p.Volatile == 'i' && fn < parsefunc.FirstGenbkiObjectID
	}
	return path != parsefunc.PathNone
}

func (a *assigner) columnType(ord int) uint32 {
	col := a.tbl.Columns[ord]
	if t, _ := columnDomainTypeOID(a.cat, a.tbl, col); t != 0 {
		return t
	}
	return a.c.TypeOID(col.Type)
}

// assignSource makes the columns of the source of an INSERT values of the columns
// that they are assigned to, or of parts of them.
func (a *assigner) assignSource(source Node, ords []int, parts []*pathTarget, stmt *parser.SelectStmt) (Node, error) {
	p, ok := source.(*Project)
	out := source.Output()
	targets := make([]Expr, len(out))
	changed := false
	untyped, sure := untypedOutputs(stmt, len(out))
	schema := slices.Clone(out)
	for i, c := range out {
		var e Expr = &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
		if ok {
			e = p.Targets[i]
		} else if stmt != nil && len(stmt.Targets) == len(out) {
			e.(*ColumnRef).pos = stmt.Targets[i].Expr.Pos()
		}
		targets[i] = e
		if i >= len(ords) {
			continue
		}
		from := uint32(0)
		if _, literal := e.(*StringConst); untyped[i] {
			from = parsefunc.UnknownOID
		} else if literal && sure {
			from = parsefunc.TextOID
		}
		assigned, err := a.assignInsert(ords, parts, i, e, from, ok || sure)
		if err != nil {
			return nil, err
		}
		if assigned != e {
			targets[i], changed = assigned, true
			schema[i].Type = a.tbl.Columns[ords[i]].Type
			if len(parts) > 0 && parts[i] != nil {
				schema[i].Type = parts[i].leaf.Type
			}
		}
	}
	if !changed {
		return source, nil
	}
	if ok {
		cp := *p
		cp.Targets, cp.schema = targets, schema
		return &cp, nil
	}
	return &Project{pos: source.Pos(), Child: source, Targets: targets, schema: schema}, nil
}

// untypedOutputs tells which of the n output columns of s are literals without a
// type. They stay so in the source of an INSERT (p_resolve_unknowns), unless a set
// operation, DISTINCT, GROUP BY or ORDER BY made them text. sure is false if goopg
// cannot tell.
func untypedOutputs(s *parser.SelectStmt, n int) (untyped []bool, sure bool) {
	untyped = make([]bool, n)
	for s != nil && s.SetOp == nil && s.SetOpOperand != nil {
		s = s.SetOpOperand
	}
	if s == nil || s.SetOp != nil || s.Distinct || len(s.ValuesRows) > 0 {
		return untyped, true
	}
	stars, at := 0, 0
	for i, t := range s.Targets {
		if _, ok := t.Expr.(*parser.StarExpr); ok {
			stars++
			at = n - (len(s.Targets) - i - 1)
			continue
		}
		switch t.Expr.(type) {
		case *parser.StringConst, *parser.NullConst:
			keys := slices.Clone(s.GroupBy)
			for _, o := range s.OrderBy {
				keys = append(keys, o.Expr)
			}
			if at < n && !slices.ContainsFunc(keys, func(k parser.Expr) bool { return isOutputKey(k, i, t.Alias) }) {
				untyped[at] = true
			}
		}
		at++
	}
	return untyped, stars < 2 && (stars == 1 || at == n)
}

// isOutputKey tells whether the sort or group key k is output column i.
func isOutputKey(k parser.Expr, i int, name string) bool {
	switch k := k.(type) {
	case *parser.IntegerConst:
		return k.Value == int64(i+1)
	case *parser.ColumnRef:
		return k.Table == "" && name != "" && k.Column == name
	}
	return false
}

// checkInsertColumns refuses a column that the list of an INSERT names twice, unless each
// time a part of it.
func checkInsertColumns(names []string, pos []int, paths [][]parser.Indirection) error {
	for i, name := range names {
		for j, before := range names[:i] {
			if name == before && (pathAt(paths, i) == nil || pathAt(paths, j) == nil) {
				return &PlanError{Pos: posOf(pos, i, 0), Code: "42701", Message: fmt.Sprintf("column \"%s\" specified more than once", name)}
			}
		}
	}
	return nil
}

func posOf(pos []int, i, otherwise int) int {
	if i < len(pos) {
		return pos[i]
	}
	return otherwise
}
