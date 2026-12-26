package optimizer

import "github.com/goopg/goopg/internal/catalog"

// CastAssigned gives e the assignment cast to the type t of its column where the
// value alone does not say how: a float4 or float8 is stored as the number it
// prints with 6 or 15 digits in a numeric, and rounds half to even as an integer.
func CastAssigned(cat catalog.Catalog, e Expr, t catalog.Type) (Expr, error) {
	if isRowValue(e) && !t.IsArray && catalog.TypeNameToOID(t.Name) == catalog.OIDText && commonTypeCanonical(t.Name) != "text" {
		// The type is a user's: coerce_record_to_complex.
		return castRecord(cat, &CastExpr{pos: e.Pos(), Operand: e, TargetType: t.Name, SourceType: "record"})
	}
	from, suffix := scalarTypeName(e), ""
	if t.IsArray {
		from, suffix = arrayElementTypeName(e), "[]"
	}
	if from != "float4" && from != "float8" && (from != "numeric" || !t.IsArray) {
		return e, nil
	}
	switch to := commonTypeCanonical(t.Name); to {
	case "numeric", "int2", "int4", "int8":
		return &CastExpr{pos: e.Pos(), Operand: e, TargetType: to + suffix, SourceType: from + suffix}, nil
	}
	return e, nil
}

func isRowValue(e Expr) bool {
	if f, ok := e.(*FuncCall); ok {
		return f.Name == "row"
	}
	_, ok := RowConstructor(e)
	return ok
}

// CastAssignedRows does it for a query whose column i goes to the type to(i).
func CastAssignedRows(cat catalog.Catalog, n Node, to func(i int) catalog.Type) (Node, error) {
	if p, ok := n.(*Project); ok && len(p.Targets) == 1 && len(p.schema) == 1 && isRowValue(p.Targets[0]) {
		e, err := CastAssigned(cat, p.Targets[0], to(0))
		if err != nil {
			return nil, err
		}
		row := *p
		row.Targets = []Expr{e}
		row.schema = append(Schema(nil), p.schema...)
		row.schema[0].Type = exprType(e)
		return &row, nil
	}
	cols := n.Output()
	targets, changed := identityResultTargets(cols), false
	schema := append(Schema(nil), cols...)
	for i := range cols {
		if e, _ := CastAssigned(cat, targets[i], to(i)); e != targets[i] {
			targets[i], schema[i].Type, changed = e, exprType(e), true
		}
	}
	if !changed {
		return n, nil
	}
	return &Project{pos: n.Pos(), Child: n, Targets: targets, schema: schema}, nil
}
