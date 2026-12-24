package optimizer

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// CastAssigned gives e the assignment cast to the type t of its column where the
// value alone does not say how: a float4 or float8 is stored as the number it
// prints with 6 or 15 digits in a numeric, and rounds half to even as an integer.
func CastAssigned(e Expr, t catalog.Type) Expr {
	if isRowValue(e) && !t.IsArray && catalog.TypeNameToOID(t.Name) == catalog.OIDText && commonTypeCanonical(t.Name) != "text" {
		// The type is a user's: coerce_record_to_complex.
		return &CastExpr{pos: e.Pos(), Operand: e, TargetType: t.Name, SourceType: "record"}
	}
	from, suffix := scalarTypeName(e), ""
	if t.IsArray {
		from, suffix = arrayElementTypeName(e), "[]"
	}
	if from != "float4" && from != "float8" && (from != "numeric" || !t.IsArray) {
		return e
	}
	switch to := commonTypeCanonical(t.Name); to {
	case "numeric", "int2", "int4", "int8":
		return &CastExpr{pos: e.Pos(), Operand: e, TargetType: to + suffix, SourceType: from + suffix}
	}
	return e
}

func isRowValue(e Expr) bool {
	if f, ok := e.(*FuncCall); ok {
		return f.Name == "row"
	}
	_, ok := RowConstructor(e)
	return ok
}

// CastAssignedRows does it for a query whose column i goes to the type to(i).
func CastAssignedRows(n Node, to func(i int) catalog.Type) Node {
	if p, ok := n.(*Project); ok && len(p.Targets) == 1 && len(p.schema) == 1 && isRowValue(p.Targets[0]) {
		row := *p
		row.Targets = []Expr{CastAssigned(p.Targets[0], to(0))}
		row.schema = append(Schema(nil), p.schema...)
		row.schema[0].Type = exprType(row.Targets[0])
		return &row
	}
	cols := n.Output()
	targets, changed := identityResultTargets(cols), false
	schema := append(Schema(nil), cols...)
	for i := range cols {
		if e := CastAssigned(targets[i], to(i)); e != targets[i] {
			targets[i], schema[i].Type, changed = e, exprType(e), true
		}
	}
	if !changed {
		return n
	}
	return &Project{pos: n.Pos(), Child: n, Targets: targets, schema: schema}
}

// castElementAssigned gives e the assignment cast to the type of an element of
// the array column col (transformAssignmentSubscripts).
func castElementAssigned(cat catalog.Catalog, e Expr, col *catalog.Column, pos int) (out Expr, err error) {
	if isUnknownTypedArg(e) {
		return e, nil // read by the input function of the type
	}
	elem := col.Type
	elem.IsArray = false
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			out, err = e, nil // a type outside the catalog: the value is read as text
		}
	}()
	c := parsefunc.NewCatalog(cat)
	from, to := argTyper{c}.typeOf(e), c.TypeOID(elem)
	if from == 0 || to == 0 || from == to {
		return e, nil
	}
	if !c.CanCoerceType([]uint32{from}, []uint32{to}, parsefunc.CoerceAssignment) {
		return nil, &PlanError{Pos: pos, Code: "42804", Hint: "You will need to rewrite or cast the expression.",
			Message: fmt.Sprintf("subscripted assignment to \"%s\" requires type %s but expression is of type %s",
				col.Name, c.FormatTypeBE(to), c.FormatTypeBE(from))}
	}
	return &CastExpr{pos: e.Pos(), Operand: e, TargetType: elem.Name, SourceType: exprType(e).Name}, nil
}
