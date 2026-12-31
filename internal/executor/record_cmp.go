package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// A record is a text here and does not know the types of its columns, as a tuple of
// PostgreSQL does (tdtypeid). They come from the expressions that are compared.

// recordColumn is one column of a record; sub are the columns of a column that is
// itself a record, nil if they are not known.
type recordColumn struct {
	typ catalog.Type
	oid uint32
	sub []recordColumn
}

// recordComparer compares the values of two expressions with record_cmp or record_eq
// (rowtypes.c).
type recordComparer struct {
	ctx         *Context
	left, right []recordColumn
}

// newRecordComparer returns nil if the operands are not both records with known columns.
func newRecordComparer(ctx *Context, left, right optimizer.Expr) *recordComparer {
	if ctx == nil || ctx.Catalog == nil || !mayBeRecord(ctx, left) || !mayBeRecord(ctx, right) {
		return nil
	}
	c := parsefunc.NewCatalog(ctxPlanCatalogBase(ctx))
	l := recordColumnsOf(ctx, c, left)
	r := l
	if right != left {
		r = recordColumnsOf(ctx, c, right)
	}
	if l == nil || r == nil {
		return nil
	}
	return &recordComparer{ctx: ctx, left: l, right: r}
}

// mayBeRecord is a test of the static type: record or a composite one, without ctx any
// that is not built in.
func mayBeRecord(ctx *Context, e optimizer.Expr) bool {
	if _, ok := rowCtorElems(e); ok {
		return true
	}
	if e == nil {
		return false
	}
	t, ok := optimizer.ExprResultType(e)
	if !ok || t.IsArray {
		return false
	}
	if strings.EqualFold(t.Name, "record") {
		return true
	}
	if ctx == nil {
		return catalog.TypeNameToOID(compositeFieldBaseTypeName(t.Name)) == catalog.OIDText && !isCharacterStringType(t) && !textIsKey(&t)
	}
	_, ok = compositeCastTarget(ctx, columnTypeName(ctx, t))
	return ok
}

func recordColumnsOf(ctx *Context, c *parsefunc.Catalog, e optimizer.Expr) []recordColumn {
	for {
		x, ok := e.(*optimizer.CastExpr)
		if !ok || x.TargetType != "record" {
			break
		}
		e = x.Operand
	}
	if elems, ok := rowCtorElems(e); ok {
		out := make([]recordColumn, len(elems))
		for i, el := range elems {
			t, _ := optimizer.ExprResultType(el)
			if lit, ok := el.(*optimizer.StringConst); ok && lit.IsUntyped() || t.Name == "" || t.Name == optimizer.UnknownTypeName {
				t = catalog.Type{Name: "text"} // transformRowExpr
			}
			out[i] = recordColumn{typ: t, oid: recordTypeOID(c, t)}
			if mayBeRecord(ctx, el) {
				out[i].sub = recordColumnsOf(ctx, c, el)
			}
		}
		return out
	}
	t, ok := optimizer.ExprResultType(e)
	if !ok {
		return nil
	}
	return recordColumnsOfType(ctx, c, t, 0)
}

func recordColumnsOfType(ctx *Context, c *parsefunc.Catalog, t catalog.Type, depth int) []recordColumn {
	if t.IsArray || depth > 20 {
		return nil
	}
	fields, ok := compositeCastTarget(ctx, columnTypeName(ctx, t))
	if !ok {
		return nil
	}
	out := make([]recordColumn, len(fields))
	for i, f := range fields {
		out[i] = recordColumn{typ: f.Type, oid: recordTypeOID(c, f.Type), sub: recordColumnsOfType(ctx, c, f.Type, depth+1)}
	}
	return out
}

// recordTypeOID is 0 for a type that cannot be found.
func recordTypeOID(c *parsefunc.Catalog, t catalog.Type) (oid uint32) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			oid = 0
		}
	}()
	if t.Name == "record" {
		return parsefunc.RecordOID
	}
	return c.TypeOID(t)
}

// compare is record_cmp, or record_eq with equality.
func (r *recordComparer) compare(a, b Datum, equality bool) (int, error) {
	return compareRecords(r.ctx, a.StringValue(), b.StringValue(), r.left, r.right, equality)
}

func compareRecords(ctx *Context, a, b string, left, right []recordColumn, equality bool) (int, error) {
	as, an, err := recordFields(a, len(left))
	if err != nil {
		return 0, err
	}
	bs, bn, err := recordFields(b, len(right))
	if err != nil {
		return 0, err
	}
	for i := 0; i < len(left) && i < len(right); i++ {
		l, r := &left[i], &right[i]
		if l.oid != r.oid && l.oid != 0 && r.oid != 0 {
			return 0, &ExecError{Code: "42804", Message: fmt.Sprintf("cannot compare dissimilar column types %s and %s at record column %d",
				typeDisplay(ctx, l), typeDisplay(ctx, r), i+1)}
		}
		if !comparableType(l.typ, equality) {
			what := "a comparison function"
			if equality {
				what = "an equality operator"
			}
			return 0, &ExecError{Code: "42883", Message: fmt.Sprintf("could not identify %s for type %s", what, typeDisplay(ctx, l))}
		}
		if an[i] || bn[i] {
			switch {
			case an[i] && bn[i]: // two NULLs are equal here
				continue
			case an[i]:
				return 1, nil
			}
			return -1, nil
		}
		cmp, err := compareRecordField(ctx, l, r, as[i], bs[i], equality)
		if cmp != 0 || err != nil {
			return cmp, err
		}
	}
	if len(left) != len(right) {
		return 0, &ExecError{Code: "42804", Message: "cannot compare record types with different numbers of columns"}
	}
	return 0, nil
}

// recordFields splits a record of n columns. That of a row with one NULL is "()".
func recordFields(s string, n int) ([]string, []bool, error) {
	vals, nulls, err := parseRecordText(s)
	if err != nil {
		return nil, nil, malformedRecord(s, 0, capitalizeDetail(err.Error()))
	}
	for len(vals) < n { // a column added later
		vals, nulls = append(vals, ""), append(nulls, true)
	}
	return vals, nulls, nil
}

func malformedRecord(s string, pos int, detail string) *ExecError {
	return &ExecError{Code: "22P02", Pos: pos, Message: `malformed record literal: "` + s + `"`, Detail: detail}
}

// comparableType says that the type has a default btree operator class, or for equality
// one of either kind.
func comparableType(t catalog.Type, equality bool) bool {
	return !optimizer.TypeLacksEquality(t) && (equality || !optimizer.TypeLacksOrdering(t))
}

func typeDisplay(ctx *Context, c *recordColumn) string {
	if c.oid == 0 {
		return c.typ.Name
	}
	return parsefunc.NewCatalog(ctxPlanCatalogBase(ctx)).FormatTypeBE(c.oid)
}

func compareRecordField(ctx *Context, l, r *recordColumn, a, b string, equality bool) (int, error) {
	if l.sub != nil && r.sub != nil {
		return compareRecords(ctx, a, b, l.sub, r.sub, equality)
	}
	if a == b {
		return 0, nil
	}
	t := l.typ
	if isCharacterStringType(t) {
		if n := t.Name; n == "bpchar" || n == "character" || n == "char" && len(t.Args) > 0 {
			a, b = strings.TrimRight(a, " "), strings.TrimRight(b, " ")
		}
		return strings.Compare(a, b), nil
	}
	if x, ok := enumElem(ctx, t.Name, a); ok && !t.IsArray {
		if y, ok := enumElem(ctx, t.Name, b); ok {
			return compareDatum(x, y, 0)
		}
	}
	av, err := typedFieldInput(ctx, t, a, 0)
	if err != nil {
		return 0, err
	}
	bv, err := typedFieldInput(ctx, t, b, 0)
	if err != nil {
		return 0, err
	}
	if av.Kind == KindString {
		if x, y := keyImage(ctx, t, av), keyImage(ctx, t, bv); x.Kind == KindBytes && y.Kind == KindBytes {
			return compareDatum(x, y, 0)
		}
		// An enum or a domain: its key in an index sorts like the value.
		col := catalog.Column{Type: t}
		if ak, e := encodeBTreeKeyForColumn(ctx, av, &col, 0); e == nil {
			if bk, e := encodeBTreeKeyForColumn(ctx, bv, &col, 0); e == nil {
				return strings.Compare(string(ak), string(bk)), nil
			}
		}
	}
	return compareDatum(av, bv, 0)
}

// recordComparison evaluates l op r for two records; ok is false when their columns are
// not known. An operator of two row constructors is no comparison of records.
func recordComparison(ctx *Context, x *optimizer.BinaryOp, l, r Datum) (Datum, bool, error) {
	if l.Kind != KindString || r.Kind != KindString || !strings.HasPrefix(l.StringValue(), "(") || !isRowCompareOp(x.Op) {
		return NullDatum, false, nil
	}
	c := newRecordComparer(ctx, x.Left, x.Right)
	if c == nil {
		return NullDatum, false, nil
	}
	cmp, err := c.compare(l, r, x.Op == parser.OpEq || x.Op == parser.OpNe)
	if err != nil {
		return NullDatum, true, err
	}
	return NewBoolDatum(cmpResult(x.Op, cmp)), true, nil
}

// recordPairs compares the elements of a row with the columns of a sub-SELECT; nil if
// none is a record. A column whose own columns are not known is taken to be like the element.
func recordPairs(ctx *Context, elems []optimizer.Expr, plan optimizer.Node) []*recordComparer {
	var out []*recordComparer
	var cols optimizer.Schema
	for i, e := range elems {
		if !mayBeRecord(ctx, e) {
			continue
		}
		if out == nil {
			out = make([]*recordComparer, len(elems))
			if plan != nil {
				cols = plan.Output()
			}
		}
		c := parsefunc.NewCatalog(ctxPlanCatalogBase(ctx))
		left := recordColumnsOf(ctx, c, e)
		if left == nil {
			continue
		}
		right := left
		if i < len(cols) {
			if r := recordColumnsOfType(ctx, c, cols[i].Type, 0); r != nil {
				right = r
			}
		}
		out[i] = &recordComparer{ctx: ctx, left: left, right: right}
	}
	return out
}

// recordInList compares a record with the values of IN, ANY or ALL; ok is false when the
// left side is none.
func recordInList(ctx *Context, x *optimizer.InExpr, operand Datum, values []Datum) (res Datum, ok bool, err error) {
	if operand.Kind != KindString || !strings.HasPrefix(operand.StringValue(), "(") || len(values) == 0 {
		return NullDatum, false, nil
	}
	pairs := recordPairs(ctx, []optimizer.Expr{x.Operand}, x.Plan)
	if pairs == nil || pairs[0] == nil {
		return NullDatum, false, nil
	}
	op, all, negated := parser.OpEq, x.AllOp && x.AnyOp != 0, x.Negated
	switch {
	case x.AnyOp != 0:
		op, negated = x.AnyOp, false
	case x.NotEqualAny:
		op, negated = parser.OpNe, false
	}
	if !isRowCompareOp(op) {
		return NullDatum, false, nil
	}
	sawNull := false
	for i, v := range values {
		if v.IsNull() {
			sawNull = true
			continue
		}
		r := pairs[0]
		if x.Plan == nil && len(x.List) == len(values) {
			if item := newRecordComparer(ctx, x.Operand, x.List[i]); item != nil {
				r = item
			}
		}
		cmp, err := r.compare(operand, v, op == parser.OpEq || op == parser.OpNe)
		if err != nil {
			return NullDatum, true, err
		}
		if cmpResult(op, cmp) != all {
			return NewBoolDatum(!all != negated), true, nil
		}
	}
	if sawNull {
		return NullDatum, true, nil
	}
	return NewBoolDatum(all != negated), true, nil
}

// recordNullTest is ExecEvalRowNullInt for a record that is not NULL itself.
func recordNullTest(ctx *Context, e optimizer.Expr, v Datum, negated bool) (result, ok bool) {
	if v.Kind != KindString || !strings.HasPrefix(v.StringValue(), "(") || !mayBeRecord(ctx, e) && !isRowDomain(ctx, e) {
		return false, false
	}
	_, nulls, err := parseRecordText(v.StringValue())
	if err != nil {
		return false, false
	}
	for _, null := range nulls {
		if null == negated {
			return false, true
		}
	}
	return true, true
}

// isRowDomain says that the type of e is a domain over a composite type.
func isRowDomain(ctx *Context, e optimizer.Expr) bool {
	t, ok := optimizer.ExprResultType(e)
	if !ok || t.IsArray || ctx == nil || ctx.Catalog == nil {
		return false
	}
	base := catalog.DomainBase(ctx.Catalog, t)
	return base.Name != t.Name && !base.IsArray && catalog.RowTypeColumns(ctx.Catalog, base) != nil
}

// recordKeys compares the sort keys that are records.
type recordKeys struct {
	keys map[int]*recordComparer // nil for a key that is none
}

func (r *recordKeys) compare(ctx *Context, keys []optimizer.SortKey, i int, a, b Datum) (int, error) {
	e := keys[i].Expr
	if _, ok := e.(*optimizer.SortUsing); ok {
		return compareSortValues(ctx, e, a, b, e.Pos())
	}
	if a.Kind == KindString && b.Kind == KindString && strings.HasPrefix(a.StringValue(), "(") {
		c, seen := r.keys[i]
		if !seen {
			if r.keys == nil {
				r.keys = map[int]*recordComparer{}
			}
			c = newRecordComparer(ctx, e, e)
			r.keys[i] = c
		}
		if c != nil {
			return c.compare(a, b, false)
		}
	}
	return compareDatumTyped(a, b, e.Pos(), e)
}

// evalRecordFunction calls one of the functions behind the operators and operator classes
// of record.
func evalRecordFunction(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		v, err := evalExprSlot(a, slot, ctx)
		if err != nil || v.IsNull() {
			return NullDatum, err // they are strict
		}
		args[i] = v
	}
	name := strings.ToLower(x.Name)
	if strings.HasPrefix(name, "hash_") {
		c := parsefunc.NewCatalog(ctxPlanCatalogBase(ctx))
		cols := recordColumnsOf(ctx, c, x.Args[0])
		if cols == nil {
			return NullDatum, unknownRecord(x)
		}
		fields := make([]catalog.Column, len(cols))
		for i := range cols {
			if t := cols[i].typ; !comparableType(t, true) {
				return NullDatum, &ExecError{Code: "42883", Message: "could not identify a hash function for type " + typeDisplay(ctx, &cols[i])}
			}
			fields[i].Type = cols[i].typ
		}
		if name == "hash_record" { // the low half of the extended hash with seed 0
			h, err := hashRecordExtended(ctx, fields, args[0], 0)
			return NewIntDatum(int64(int32(uint32(h)))), err
		}
		h, err := hashRecordExtended(ctx, fields, args[0], uint64(args[1].Int))
		return NewIntDatum(int64(h)), err
	}
	r := newRecordComparer(ctx, x.Args[0], x.Args[1])
	if r == nil {
		return NullDatum, unknownRecord(x)
	}
	if strings.HasPrefix(name, "record_image_") {
		same, err := r.sameImage(args[0].StringValue(), args[1].StringValue())
		return NewBoolDatum(same == (name == "record_image_eq")), err
	}
	cmp, err := r.compare(args[0], args[1], name == "record_eq" || name == "record_ne")
	if err != nil {
		return NullDatum, err
	}
	switch name {
	case "btrecordcmp":
		return NewIntDatum(int64(min(max(cmp, -1), 1))), nil
	case "record_larger":
		return args[btoi(cmp <= 0)], nil
	case "record_smaller":
		return args[btoi(cmp >= 0)], nil
	}
	op := map[string]parser.OpCode{"record_eq": parser.OpEq, "record_ne": parser.OpNe, "record_lt": parser.OpLt,
		"record_le": parser.OpLe, "record_gt": parser.OpGt, "record_ge": parser.OpGe}[name]
	return NewBoolDatum(cmpResult(op, cmp)), nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// unknownRecord refuses a record whose columns are not known here.
func unknownRecord(x *optimizer.FuncCall) error {
	return &ExecError{Code: "0A000", Pos: x.Pos(), Message: x.Name + "() of a record with unknown columns is not supported"}
}

// sameImage is record_image_eq. The texts of two values differ if their bytes do.
func (r *recordComparer) sameImage(a, b string) (bool, error) {
	as, an, err := recordFields(a, len(r.left))
	if err != nil {
		return false, err
	}
	bs, bn, err := recordFields(b, len(r.right))
	if err != nil {
		return false, err
	}
	for i := 0; i < len(r.left) && i < len(r.right); i++ {
		if l, rt := &r.left[i], &r.right[i]; l.oid != rt.oid && l.oid != 0 && rt.oid != 0 {
			return false, &ExecError{Code: "42804", Message: fmt.Sprintf("cannot compare dissimilar column types %s and %s at record column %d",
				typeDisplay(r.ctx, l), typeDisplay(r.ctx, rt), i+1)}
		}
		if an[i] != bn[i] || as[i] != bs[i] {
			return false, nil
		}
	}
	if len(r.left) != len(r.right) {
		return false, &ExecError{Code: "42804", Message: "cannot compare record types with different numbers of columns"}
	}
	return true, nil
}
