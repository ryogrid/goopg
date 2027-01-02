package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// sortKey is addTargetToSortList: the key for the ORDER BY item sb, whose
// expression is e.
func sortKey(cat catalog.Catalog, sb parser.SortBy, e Expr) (SortKey, error) {
	k := SortKey{Expr: e, Desc: sb.Desc, NullsFirst: sortByNullsFirst(sb)}
	if sb.UsingOp == "" {
		// addTargetToSortList reports at the ORDER BY item, which sb.Pos()
		// keeps after sb.Expr has become the select-list expression it names.
		pos := sb.Pos()
		if pos <= 0 {
			pos = sb.Expr.Pos()
		}
		return k, checkOrderingType(cat, e, pos)
	}
	if cat == nil && sb.UsingOp != "<" && sb.UsingOp != ">" {
		return k, &PlanError{Pos: sb.UsingPos(), Code: "XX000", Message: "no catalog to look up operator " + sb.UsingOp}
	}
	u, err := resolveSortUsing(cat, sb, e)
	if err != nil || u == nil {
		return k, err
	}
	k.Expr, k.Desc = u, u.Greater
	if sb.NullsFirst == nil {
		k.NullsFirst = u.Greater
	}
	return k, nil
}

// resolveSortUsing finds the operator of `ORDER BY e USING op`, which has to be
// the "<" or ">" of a btree operator family (get_ordering_op_properties). It
// returns nil for the operators that stand for ASC and DESC.
func resolveSortUsing(cat catalog.Catalog, sb parser.SortBy, e Expr) (*SortUsing, error) {
	schema, name, qualified := strings.Cut(sb.UsingOp, ".")
	if !qualified {
		schema, name = "", sb.UsingOp
	}
	if strings.IndexByte("~!@#^&|`?+-*/%<>=", name[0]) < 0 {
		return nil, nil // int4lt and the like, which older versions of goopg took
	}
	if (name == "<" || name == ">") && (schema == "pg_catalog" || !catalog.UserOperatorNamed(cat, name)) {
		return nil, nil
	}
	r, err := ResolveOperator(cat, sb.UsingPos(), parser.OperatorName{Schema: schema, Name: name}, []Expr{e, e})
	if err != nil {
		return nil, err
	}
	if r.Builtin || r.Call.OID < parsefunc.FirstGenbkiObjectID {
		switch name {
		case "<", ">", "~<~", "~>~", "*<", "*>":
			return nil, nil
		}
		return nil, noOrderingOperator(sb, name)
	}
	c := parsefunc.NewCatalog(cat)
	op, im := c.Oper(r.Call.OID), catalog.BaseInMemory(cat)
	if op == nil || im == nil {
		return nil, noOrderingOperator(sb, name)
	}
	if t := typeOrZero(c, e); t != 0 && t != parsefunc.UnknownOID && !(c.IsBinaryCoercible(t, op.Left) && c.IsBinaryCoercible(t, op.Right)) {
		return nil, &PlanError{Pos: sb.UsingPos(), Code: "42883", Message: fmt.Sprintf("operator requires run-time type coercion: %s %s %s",
			c.FormatTypeBE(t), sb.UsingOp, c.FormatTypeBE(t))}
	}
	u := &SortUsing{pos: e.Pos(), Operand: e, Op: r.Call.OID, Name: r.Display}
	ops := im.ListAmOpMembers()
	in := uint32(0)
	for _, m := range ops {
		if m.OperOID == u.Op && m.Method == btreeAccessMethod && (m.Strategy == 1 || m.Strategy == 5) && m.LeftType == m.RightType {
			u.Family, u.Greater, in = m.FamilyOID, m.Strategy == 5, m.LeftType
			break
		}
	}
	if u.Family == 0 {
		return nil, noOrderingOperator(sb, name)
	}
	u.OwnEquality = true
	for _, m := range ops {
		if m.FamilyOID == u.Family && m.Strategy == 3 && m.LeftType == in && m.RightType == in {
			u.Equality = m.OperOID
			proc := m.OperOID
			if o := c.Oper(m.OperOID); o != nil {
				proc = o.Code
			}
			left, right := builtinEquality(cat, proc)
			u.OwnEquality = left == 0 || left != right
		}
	}
	for _, m := range im.ListAmProcMembers() {
		if m.FamilyOID == u.Family && m.ProcNum == 1 && m.LeftType == in && m.RightType == in {
			u.Compare = comparisonCall(cat, c, m.ProcOID, exprType(e))
		}
	}
	if u.Equality == 0 {
		return nil, noOrderingOperator(sb, name)
	}
	if u.Compare == nil {
		return nil, &PlanError{Code: "XX000", Message: fmt.Sprintf("missing support function 1(%d,%d) in opfamily %d", in, in, u.Family)}
	}
	return u, nil
}

// checkOwnEquality refuses an ORDER BY item that would decide which rows are
// equal for DISTINCT or GROUP BY too, by an "=" that goopg cannot use there.
func checkOwnEquality(sb parser.SortBy, k SortKey) error {
	if u, ok := k.Expr.(*SortUsing); ok && u.OwnEquality {
		return &PlanError{Pos: sb.UsingPos(), Code: "0A000", Message: fmt.Sprintf("DISTINCT or GROUP BY with the equality operator of the operator family of %s is not supported", u.Name)}
	}
	return nil
}

// checkRangeOffsets refuses RANGE with an offset if there is not one ORDER BY item,
// or its operator family has no in_range function (transformWindowDefinitions,
// transformFrameOffset). goopg stores no in_range function in a family of a user.
func checkRangeOffsets(cat catalog.Catalog, w *parser.WindowDef, order []SortKey) error {
	f := w.Frame
	if f == nil || f.Mode != parser.FrameModeRange || f.StartOffset == nil && f.EndOffset == nil {
		return nil
	}
	if len(order) != 1 {
		return &PlanError{Pos: w.Pos(), Code: "42P20", Message: "RANGE with offset PRECEDING/FOLLOWING requires exactly one ORDER BY column"}
	}
	u, ok := order[0].Expr.(*SortUsing)
	if !ok {
		return nil
	}
	for _, offset := range []parser.Expr{f.StartOffset, f.EndOffset} {
		if offset != nil {
			c := parsefunc.NewCatalog(cat)
			return &PlanError{Pos: offset.Pos(), Code: "0A000", Message: "RANGE with offset PRECEDING/FOLLOWING is not supported for column type " + c.FormatTypeBE(typeOrZero(c, u))}
		}
	}
	return nil
}

func noOrderingOperator(sb parser.SortBy, name string) error {
	return &PlanError{Pos: sb.UsingPos(), Code: "42809",
		Message: fmt.Sprintf("operator %s is not a valid ordering operator", name),
		Hint:    "Ordering operators must be \"<\" or \">\" members of btree operator families."}
}

const btreeAccessMethod = 403 // BTREE_AM_OID

// comparisonCall calls the function proc for the columns 0 and 1, of type t.
func comparisonCall(cat catalog.Catalog, c *parsefunc.Catalog, proc uint32, t catalog.Type) Expr {
	p := c.Proc(proc)
	if p == nil {
		return nil
	}
	call := &FuncCall{Name: p.Name, Args: []Expr{&ColumnRef{Index: 0, Type: t}, &ColumnRef{Index: 1, Type: t}}, ReturnType: "int4", ResultOID: parsefunc.Int4OID}
	if r := c.Routine(proc); r != nil {
		if p.Schema != "" {
			call.Name = p.Schema + "." + p.Name
		}
		call.RoutineOID, call.Cost = r.OID, routineProCost(r)
		noteRoutine(cat, r)
	}
	return call
}

// SortOperand is what a sort key's values are.
func SortOperand(e Expr) Expr {
	if u, ok := e.(*SortUsing); ok {
		return u.Operand
	}
	return e
}

// withSortOperand gives the key old another expression with the same value.
func withSortOperand(old, e Expr) Expr {
	if u, ok := old.(*SortUsing); ok {
		return u.withOperand(e)
	}
	return e
}
