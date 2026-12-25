package optimizer

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// An assignment to a part of a column: an element or a slice of an array, a field, or a
// part of one of these (transformAssignmentIndirection). It changes the old value of the
// column; an INSERT starts with NULL.

// pathTarget is the part of the column ord that a statement assigns to.
type pathTarget struct {
	ord, pos int
	steps    []pathStep
	leaf     catalog.Column // the part, with the name that errors have for it
	element  bool           // the last step is a subscript
}

// pathStep leads from a value of type typ, or of the domain over it, to a part of it.
type pathStep struct {
	typ, domain   uint32
	subs          []*parser.ArraySubscriptExpr // or a field
	slice, hstore bool
	field, fields int
	fieldName     string // for EXPLAIN
	args          []Expr // the subscripts, for a slice the pairs of bounds
}

const (
	assignElementFunc = "array_assign_subscript"
	assignSliceFunc   = "array_assign_slice"
	assignFieldFunc   = "field_store"
	assignJSONBFunc   = "jsonb_assign_subscript"
)

// path finds the steps of an assignment to a part of column ord.
func (a *assigner) path(ord, pos int, path []parser.Indirection) (t *pathTarget, err error) {
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(parsefunc.Unresolved)
			if !ok {
				panic(p)
			}
			t, err = nil, &PlanError{Pos: pos, Code: "0A000", Message: fmt.Sprintf("assignment to a part of column \"%s\" is not supported: %v", a.tbl.Columns[ord].Name, u)}
		}
	}()
	col := a.tbl.Columns[ord]
	t = &pathTarget{ord: ord, pos: pos, leaf: catalog.Column{Name: col.Name}}
	cur, args := a.columnType(ord), col.Type.Args
	if cur == 0 {
		parsefunc.Fail("type of column " + col.Name)
	}
	for i := 0; i < len(path); {
		st := pathStep{typ: a.c.GetBaseType(cur)}
		if st.typ != cur {
			st.domain = cur
		}
		if path[i].Star {
			return nil, &PlanError{Pos: pos, Code: "0A000", Message: "row expansion via \"*\" is not supported here"}
		}
		if path[i].Subscript == nil {
			name := path[i].Field
			var cols []compositeField
			if a.c.TypType(st.typ) == 'c' {
				cols, _ = compositeTypeFields(a.cat, catalog.Type{Name: a.c.GoopgTypeName(st.typ)})
			}
			if len(cols) == 0 {
				return nil, &PlanError{Pos: pos, Code: "42804", Message: fmt.Sprintf("cannot assign to field \"%s\" of column \"%s\" because its type %s is not a composite type",
					name, t.leaf.Name, a.c.FormatTypeBE(cur))}
			}
			st.fields = len(cols)
			if st.field = slices.IndexFunc(cols, func(f compositeField) bool { return f.name == name }); st.field < 0 {
				return nil, &PlanError{Pos: pos, Code: "42703", Message: fmt.Sprintf("cannot assign to field \"%s\" of column \"%s\" because there is no such column in data type %s",
					name, t.leaf.Name, a.c.FormatTypeBE(cur))}
			}
			f := cols[st.field]
			st.fieldName = f.name
			cur, args = a.c.TypeOID(f.typ), f.typ.Args
			if cur == 0 {
				parsefunc.Fail("type of field " + name)
			}
			t.leaf.Name, t.element = name, false
			t.steps = append(t.steps, st)
			i++
			continue
		}
		for ; i < len(path) && path[i].Subscript != nil; i++ {
			st.subs = append(st.subs, path[i].Subscript)
			st.slice = st.slice || path[i].Subscript.IsSlice
		}
		switch st.typ { // transformContainerType
		case catalog.OIDInt2vector:
			st.typ = a.c.TypeOID(catalog.Type{Name: "int2", IsArray: true})
		case catalog.OIDOidvector:
			st.typ = a.c.TypeOID(catalog.Type{Name: "oid", IsArray: true})
		}
		ti := a.c.Type(st.typ)
		if ti == nil {
			parsefunc.Fail("type of column " + t.leaf.Name)
		}
		elem := uint32(0)
		switch ti.Subscript {
		case 'a', 'r':
			if elem = ti.Elem; ti.Subscript == 'r' && ti.Name != "point" {
				parsefunc.Fail("subscripts of type " + ti.Name)
			}
		case 'h':
			if st.slice || len(st.subs) != 1 {
				return nil, errHstoreOneSubscript()
			}
			st.hstore, elem = true, parsefunc.TextOID
		case 0, '-':
		default:
			if st.typ == catalog.OIDJsonb {
				for _, s := range st.subs {
					if s.IsSlice {
						last := s.Upper
						if last == nil {
							last = s.Index
						}
						at := pos
						if last != nil {
							at = last.Pos()
						}
						return nil, &PlanError{Pos: at, Code: "42804", Message: "jsonb subscript does not support slices"}
					}
				}
				elem = st.typ
				break
			}
			parsefunc.Fail("subscripts of type " + ti.Name)
		}
		if elem == 0 {
			return nil, &PlanError{Pos: pos, Code: "42804", Message: fmt.Sprintf("cannot subscript type %s because it does not support subscripting", a.c.FormatTypeBE(st.typ))}
		}
		if len(st.subs) > maxDim && st.typ != catalog.OIDJsonb {
			return nil, &PlanError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (%d)", len(st.subs), maxDim)}
		}
		if cur = elem; st.slice {
			cur = st.typ
		}
		t.element = true
		t.steps = append(t.steps, st)
	}
	name := a.c.GoopgTypeName(cur)
	t.leaf.Type = catalog.Type{Name: strings.TrimSuffix(name, "[]"), IsArray: strings.HasSuffix(name, "[]"), Args: args}
	return t, nil
}

// subscripts resolves the subscripts of the steps.
func (a *assigner) subscripts(t *pathTarget, ctx *resolveContext) error {
	for i := range t.steps {
		st := &t.steps[i]
		for _, b := range st.bounds() {
			var e Expr = &NullConst{pos: t.pos} // left out
			if b != nil {
				var err error
				if e, err = resolveExpr(b, ctx); err != nil {
					return err
				}
				if st.typ == catalog.OIDJsonb {
					typ, err := jsonbSubscriptType(a.c, typeOrZero(a.c, e), exprStartPos(e))
					if err != nil {
						return err
					}
					st.args = append(st.args, &CastExpr{pos: b.Pos(), Operand: e, TargetType: typ, SourceType: exprType(e).Name})
					continue
				}
				if st.hstore {
					e, err = hstoreSubscript(a.c, e, a.cat)
				} else {
					e, err = a.subscript(typedNull(e, "int4"))
				}
				if err != nil {
					return err
				}
			}
			st.args = append(st.args, e)
		}
	}
	return nil
}

// bounds lists the subscripts of a step, for a slice in pairs with nil for one left out.
func (st *pathStep) bounds() []parser.Expr {
	var out []parser.Expr
	if st.slice {
		for _, s := range fullSlices(slices.Clone(st.subs)) {
			out = append(out, s.Index, s.Upper)
		}
		return out
	}
	for _, s := range st.subs {
		out = append(out, s.Index)
	}
	return out
}

// subscript coerces e to the type of a subscript.
func (a *assigner) subscript(e Expr) (Expr, error) {
	int4 := catalog.Type{Name: "int4"}
	if typer := paramTyper(a.cat); typer != nil {
		if p := openParam(typer, e); p != nil {
			typer.Settle(p.Number, int4)
		}
	}
	out, err := a.assignTo(&catalog.Column{Type: int4}, e, 0, true)
	if pe, ok := err.(*PlanError); ok && pe.Code == "42804" {
		return nil, &PlanError{Pos: exprStartPos(e), Code: "42804", Message: "array subscript must have type integer"}
	}
	if c, ok := out.(*CastExpr); ok {
		c.Assigned = nil
	}
	return out, err
}

// coerce makes e, of type from if that is not 0, a value of the part.
func (a *assigner) coerce(t *pathTarget, e Expr, from uint32, sure bool) (Expr, error) {
	out, err := a.assignTo(&t.leaf, e, from, sure)
	if pe, ok := err.(*PlanError); ok && pe.Code == "42804" {
		pe.Pos = t.pos
		if t.element {
			pe.Message = strings.Replace(strings.Replace(pe.Message, "column", "subscripted assignment to", 1), "is of type", "requires type", 1)
		} else {
			pe.Message = strings.Replace(pe.Message, "column", "subfield", 1)
		}
	}
	if err == nil {
		out, err = foldValue(out, a.cat)
	}
	return out, err
}

// store returns the value of base with the part replaced by val.
func (a *assigner) store(t *pathTarget, base, val Expr) Expr { return a.storeSteps(t, 0, base, val) }

func (a *assigner) storeSteps(t *pathTarget, i int, base, val Expr) Expr {
	if i == len(t.steps) {
		return val
	}
	st := t.steps[i]
	name := a.c.GoopgTypeName(st.typ)
	part := &CaseTestExpr{Type: catalog.Type{Name: strings.TrimSuffix(name, "[]")}}
	args := []Expr{base, a.storeSteps(t, i+1, part, val)}
	f := &FuncCall{pos: t.pos, ReturnType: name}
	switch {
	case st.subs == nil:
		f.Name = assignFieldFunc
		args = append(args, &IntegerConst{Value: int64(st.field)}, &IntegerConst{Value: int64(st.fields)}, &StringConst{Value: st.fieldName})
	case st.typ == catalog.OIDJsonb:
		f.Name = assignJSONBFunc
	case st.slice:
		f.Name = assignSliceFunc
	case st.hstore:
		f.Name = HstoreAssignFunc
	default:
		f.Name = assignElementFunc
	}
	f.Args = append(args, st.args...)
	if i > 0 && st.domain != 0 {
		return &CastExpr{pos: t.pos, Operand: f, TargetType: a.c.GoopgTypeName(st.domain), SourceType: name}
	}
	return f
}

// setColumn enters e, the value of column ord, in the list set of all columns.
func (a *assigner) setColumn(set []Expr, ord int, e Expr) error {
	if set[ord] != nil {
		return a.assignedTwice(ord)
	}
	var err error
	set[ord], err = a.assign(ord, e)
	return err
}

func (a *assigner) assignedTwice(ord int) error {
	return &PlanError{Code: "42601", Message: fmt.Sprintf("multiple assignments to same column \"%s\"", a.tbl.Columns[ord].Name)}
}

// setPart is setColumn for val, a value of the part t of a column. base is the column
// before the statement. The parts of one column follow each other, and only the result of
// all is a value of the column, that its domain checks.
func (a *assigner) setPart(set []Expr, t *pathTarget, base, val Expr) error {
	was, more := a.parts[t.ord]
	if set[t.ord] != nil && !more {
		return a.assignedTwice(t.ord)
	}
	if more {
		base = was
	}
	if a.parts == nil {
		a.parts = map[int]Expr{}
	}
	e := a.store(t, base, val)
	a.parts[t.ord] = e
	out, err := a.assignFrom(t.ord, e, t.steps[0].typ, true)
	set[t.ord] = out
	return err
}

// assignTarget resolves the assignment of e to column name, or to the part of it at path.
func (a *assigner) assignTarget(set []Expr, ord, pos int, path []parser.Indirection, e Expr, ctx *resolveContext) error {
	if len(path) == 0 {
		return a.setColumn(set, ord, e)
	}
	t, err := a.path(ord, pos, path)
	if err == nil {
		err = a.subscripts(t, ctx)
	}
	if err != nil {
		return err
	}
	if e, err = a.coerce(t, e, 0, true); err != nil {
		return err
	}
	b := ctx.bindings[0] // the target of the statement
	col := a.tbl.Columns[ord]
	dom, elem := columnDomainTypeOID(a.cat, a.tbl, col)
	base := &ColumnRef{pos: pos, Index: b.offset + ord, Name: col.Name, Type: col.Type, SourceTableIdx: b.sourceIdx, DomainTypeOID: dom, DomainElemOID: elem}
	return a.setPart(set, t, base, e)
}

// insertTargets are the targets of the columns of an INSERT that name a part of a column,
// nil for the others.
func (a *assigner) insertTargets(ords, pos []int, paths [][]parser.Indirection, ctx *resolveContext) ([]*pathTarget, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	out := make([]*pathTarget, len(ords))
	for i, ord := range ords {
		p := pathAt(paths, i)
		if p == nil {
			continue
		}
		t, err := a.path(ord, posOf(pos, i, 0), p)
		if err == nil {
			err = a.subscripts(t, ctx)
		}
		if err != nil {
			return nil, err
		}
		out[i] = t
	}
	return out, nil
}

// assignInsert is assignFrom for the i-th value of an INSERT, whose targets are parts if
// they are not nil.
func (a *assigner) assignInsert(ords []int, parts []*pathTarget, i int, e Expr, from uint32, sure bool) (Expr, error) {
	if i < len(parts) && parts[i] != nil {
		return a.coerce(parts[i], e, from, sure)
	}
	return a.assignFrom(ords[i], e, from, sure)
}

// joinParts makes one value of those that go to parts of the same column. It returns the
// columns, each once, and their values.
func (a *assigner) joinParts(ords []int, parts []*pathTarget, vals []Expr) ([]int, []Expr, error) {
	if len(parts) == 0 {
		return ords, vals, nil
	}
	a.parts = nil
	set := make([]Expr, len(a.tbl.Columns))
	var out []int
	for i, ord := range ords {
		if !slices.Contains(out, ord) {
			out = append(out, ord)
		}
		if parts[i] == nil {
			set[ord] = vals[i]
			continue
		}
		null := &NullConst{pos: parts[i].pos, Type: catalog.Type{Name: a.c.GoopgTypeName(parts[i].steps[0].typ)}}
		if err := a.setPart(set, parts[i], null, vals[i]); err != nil {
			return nil, nil, err
		}
	}
	joined := make([]Expr, len(out))
	for i, ord := range out {
		joined[i] = set[ord]
	}
	return out, joined, nil
}

// joinSourceParts is joinParts for the columns of the source of an INSERT.
func (a *assigner) joinSourceParts(source Node, ords []int, parts []*pathTarget, pos int) (Node, []int, error) {
	if len(parts) == 0 {
		return source, ords, nil
	}
	out := source.Output()
	refs := make([]Expr, len(ords))
	for i := range ords {
		c := out[i]
		refs[i] = &ColumnRef{pos: pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	cols, vals, err := a.joinParts(ords, parts, refs)
	if err != nil {
		return nil, nil, err
	}
	schema := make(Schema, len(cols))
	for i, ord := range cols {
		c := a.tbl.Columns[ord]
		schema[i] = SchemaColumn{Name: c.Name, Type: c.Type}
	}
	return &Project{pos: pos, Child: source, Targets: vals, schema: schema}, cols, nil
}

// insertedColumns is names with the columns of which several parts are named only once.
func insertedColumns(names []string, paths [][]parser.Indirection) []string {
	if paths == nil {
		return names
	}
	var out []string
	for _, n := range names {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

func pathAt(paths [][]parser.Indirection, i int) []parser.Indirection {
	if i < len(paths) {
		return paths[i]
	}
	return nil
}

// defaultInPart is the error of DEFAULT for a part of a column (transformAssignedExpr).
func defaultInPart(path []parser.Indirection, pos int) error {
	if path[0].Subscript != nil {
		return &PlanError{Pos: pos, Code: "0A000", Message: "cannot set an array element to DEFAULT"}
	}
	return &PlanError{Pos: pos, Code: "0A000", Message: "cannot set a subfield to DEFAULT"}
}

// AssignedType is the type of what an assignment to the part of a column at path takes,
// 0 if there is none.
func AssignedType(cat catalog.Catalog, tbl *catalog.Table, ord int, path []parser.Indirection) uint32 {
	a := newAssigner(cat, tbl)
	if len(path) == 0 {
		return a.columnType(ord)
	}
	t, err := a.path(ord, 0, path)
	if err != nil {
		return 0
	}
	return a.c.TypeOID(t.leaf.Type)
}

// Part is the part at a path of a value of some type.
type Part struct {
	Type catalog.Type
	// Subscripts are those in the path, SubscriptTypes what each must be: no type for
	// one of jsonb, which is int4 or text.
	Subscripts     []parser.Expr
	SubscriptTypes []catalog.Type
	// Store makes the new value of a row of the old value, one for the part and the
	// subscripts.
	Store Expr
}

// NewPart finds the part at path of a value of type typ, which errors call name.
func NewPart(cat catalog.Catalog, name string, typ catalog.Type, path []parser.Indirection) (*Part, error) {
	a := newAssigner(cat, &catalog.Table{Columns: []catalog.Column{{Name: name, Type: typ}}})
	t, err := a.path(0, 0, path)
	if err != nil {
		return nil, err
	}
	p := &Part{Type: t.leaf.Type}
	for i := range t.steps {
		st := &t.steps[i]
		for _, b := range st.bounds() {
			var e Expr = &NullConst{} // left out
			if b != nil {
				p.Subscripts = append(p.Subscripts, b)
				typ := catalog.Type{Name: "int4"}
				if st.hstore {
					typ.Name = "text"
				} else if st.typ == catalog.OIDJsonb {
					typ.Name = ""
				}
				p.SubscriptTypes = append(p.SubscriptTypes, typ)
				e = &ColumnRef{Index: 1 + len(p.Subscripts), Type: catalog.Type{Name: cmp.Or(typ.Name, "int4")}}
			}
			st.args = append(st.args, e)
		}
	}
	p.Store = a.store(t, &ColumnRef{Index: 0, Name: name, Type: typ}, &ColumnRef{Index: 1, Name: name, Type: p.Type})
	return p, nil
}
