package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// checkRecordOperand refuses a literal without a type that is compared with a record,
// also with one of a named type: the operator is one of record, which has no input
// function (record_in).
func checkRecordOperand(cat catalog.Catalog, op parser.OpCode, l, r Expr) error {
	switch op {
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
	default:
		return nil
	}
	if cat == nil {
		return nil
	}
	lit, other := l, r
	if _, ok := lit.(*StringConst); !ok {
		lit, other = r, l
	}
	if s, ok := lit.(*StringConst); !ok || !s.IsUntyped() || s.BitString || !isRecordExpr(cat, other) {
		return nil
	}
	return anonymousRecordInput(lit.Pos())
}

func anonymousRecordInput(pos int) error {
	return &PlanError{Pos: pos, Code: "0A000", Message: "input of anonymous composite types is not implemented"}
}

// isRecordExpr is type_is_rowtype for the type of e: record, a composite type or a
// domain over one.
func isRecordExpr(cat catalog.Catalog, e Expr) bool {
	if _, _, ok := recordElems(e); ok {
		return true
	}
	t := exprType(e)
	if t.IsArray || t.Name == "" {
		return false
	}
	t = catalog.DomainBase(cat, t)
	return t.Name == "record" || !t.IsArray && catalog.RowTypeColumns(cat, t) != nil
}

// recordElems are the columns of `(a, b)`, ROW(a, b) or a reference to a row; typed says
// that the row has the type of a table.
func recordElems(e Expr) (elems []Expr, typed, ok bool) {
	if x, ok := e.(*RowExpr); ok {
		return x.Elems, x.RowTypeOID != 0, true
	}
	if x, ok := e.(*FuncCall); ok && !x.Star && x.Op == nil && strings.EqualFold(x.Name, "row") {
		return x.Args, false, true
	}
	return nil, false, false
}

// castRecord is coerce_record_to_complex (parse_coerce.c) for the cast of a row to a
// composite type, which is an assignment if it is not explicit: it gives each column its
// type. Other casts it returns unchanged.
func castRecord(cat catalog.Catalog, x *CastExpr) (Expr, error) {
	return castRecordTo(cat, x, catalog.Type{Name: x.TargetType})
}

// castRecordTo is castRecord to the type t, which can say more than the name in x.
func castRecordTo(cat catalog.Catalog, x *CastExpr, t catalog.Type) (out Expr, err error) {
	if cat == nil {
		return x, nil
	}
	if s, ok := x.Operand.(*StringConst); ok && s.IsUntyped() && x.TargetType == "record" {
		return nil, anonymousRecordInput(s.Pos())
	}
	elems, typed, ok := recordElems(x.Operand)
	if !ok || typed {
		return x, nil
	}
	cols := catalog.RowTypeColumns(cat, t)
	if cols == nil {
		return x, nil
	}
	c := parsefunc.NewCatalog(cat)
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			out, err = x, nil
		}
	}()
	refuse := func(pos int, detail string) error {
		if pos == 0 {
			pos = x.Operand.Pos()
		}
		return &PlanError{Pos: pos, Code: "42846", Detail: detail,
			Message: "cannot cast type record to " + c.FormatTypeBE(c.TypeOID(t))}
	}
	row := &RowExpr{pos: x.Operand.Pos(), Constructor: true}
	args := argTyper{c}
	cc := parsefunc.CoerceExplicit
	if !x.Explicit {
		cc = parsefunc.CoerceAssignment
	}
	for i, col := range cols {
		if i >= len(elems) {
			return nil, refuse(x.pos, "Input has too few columns.")
		}
		from, to := args.typeOf(elems[i]), c.TypeOID(col.Type)
		if !c.CanCoerceType([]uint32{from}, []uint32{to}, cc) {
			return nil, refuse(exprStartPos(elems[i]), fmt.Sprintf("Cannot cast type %s to %s in column %d.", c.FormatTypeBE(from), c.FormatTypeBE(to), i+1))
		}
		name := c.GoopgTypeName(to)
		mod := encodeTypmod(col.Type.Name, col.Type.Args)
		el := elems[i]
		if from != to || mod != 0 {
			if from == parsefunc.UnknownOID {
				if err := checkConstant(cat, el, name); err != nil {
					return nil, err
				}
				field := &CastExpr{pos: el.Pos(), Operand: el, TargetType: name, SourceType: UnknownTypeName, Typmod: mod, Explicit: true}
				if !x.Explicit {
					field.Typmod, field.Explicit, field.Assigned = 0, false, &col
				}
				el = field
			} else if !x.Explicit {
				field := &CastExpr{pos: el.Pos(), Operand: el, TargetType: name, SourceType: exprType(el).Name, Assigned: &col}
				if el, err = coerceCast(cat, field, cc); err != nil {
					return nil, err
				}
			} else if el, err = resolveCast(cat, el.Pos(), el, name, mod); err != nil {
				return nil, err
			}
			if c, ok := el.(*CastExpr); ok {
				if r, ok := c.Operand.(*RowExpr); ok {
					r.ImplicitCast = true
				}
			}
		}
		row.Elems, row.Types = append(row.Elems, el), append(row.Types, col.Type)
	}
	if len(elems) > len(cols) {
		return nil, refuse(x.pos, "Input has too many columns.")
	}
	cp := *x
	cp.Operand = row
	return &cp, nil
}

// unhashableRecords says that l = r compares records whose texts can differ although
// they are equal, or whose columns are not known. Such a join runs as a nested loop:
// the texts are what a hash or merge join would compare.
func unhashableRecords(l, r Expr) bool {
	le, _, lok := recordElems(l)
	re, _, rok := recordElems(r)
	if !lok && !rok {
		return exprType(l).Name == "record" || exprType(r).Name == "record"
	}
	if !lok || !rok {
		return true
	}
	safe := func(e Expr) bool {
		t := exprType(e)
		switch commonTypeCanonical(t.Name) {
		case "int2", "int4", "int8", "oid", "bool", "text", "varchar", "name", "date", "timestamp", "timestamptz", "uuid", "bytea":
			return !t.IsArray
		}
		return false
	}
	for i := range min(len(le), len(re)) {
		if commonTypeCanonical(exprType(le[i]).Name) != commonTypeCanonical(exprType(re[i]).Name) {
			return true
		}
	}
	// Records of different lengths have different hashes, so that a hash join does not
	// come to compare them, which is an error.
	unsafe := func(e Expr) bool { return !safe(e) }
	return slices.ContainsFunc(le, unsafe) || slices.ContainsFunc(re, unsafe)
}
