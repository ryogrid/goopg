package optimizer

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// newCollate is transformCollateClause. A type that is not known for certain passes.
func newCollate(cat catalog.Catalog, x *parser.CollateExpr, operand Expr) (Expr, error) {
	if cat != nil {
		c := parsefunc.NewCatalog(cat)
		if oid := typeOrZero(c, operand); oid != 0 && oid != parsefunc.UnknownOID {
			if t := c.Type(oid); t != nil && t.Collation == 0 {
				return nil, &PlanError{Pos: x.Pos(), Code: "42804", Message: "collations are not supported by type " + c.FormatTypeBE(oid)}
			}
		}
	}
	if im := inMemoryCat(cat); im != nil && !x.Implicit {
		db := uint32(0)
		if sp := searchPathOf(cat); sp != nil {
			db = sp.DBOid
		}
		if _, err := im.LookupCollation(x.CollationSchema, x.CollationName, catalog.NamespaceDBOid(db)); err != nil {
			return nil, &PlanError{Pos: x.Pos(), Code: err.Code, Message: err.Message}
		}
	}
	if st := planStateOf(cat); st != nil {
		st.collateClauses++
	}
	return &CollateExpr{pos: x.Pos(), Operand: operand, CollationName: x.CollationName, Implicit: x.Implicit}, nil
}

// checkCollations is the error of assign_collations for an expression over args whose
// COLLATE clauses contradict each other. Only a statement with two of them can have it.
func checkCollations(cat catalog.Catalog, args ...Expr) error {
	st := planStateOf(cat)
	if st == nil || st.collateClauses < 2 {
		return nil
	}
	var first *CollateExpr
	for _, a := range args {
		c := collateClauseOf(cat, a)
		switch {
		case c == nil:
		case first == nil:
			first = c
		case first.CollationName != c.CollationName:
			return &PlanError{Pos: c.pos, Code: "42P21", Message: fmt.Sprintf("collation mismatch between explicit collations %q and %q", first.CollationName, c.CollationName)}
		}
	}
	return nil
}

// collateClauseOf is the clause that gives e its collation, or nil.
func collateClauseOf(cat catalog.Catalog, e Expr) *CollateExpr {
	if c, ok := e.(*CollateExpr); ok {
		if c.Implicit {
			return nil
		}
		return c
	}
	if fc, ok := e.(*FuncCall); ok && isRowCall(fc) {
		return nil // its type says text
	}
	if e == nil || !Collatable(cat, exprType(e)) {
		return nil
	}
	var buf [4]exprSlot
	slots, _ := exprChildSlots(buf[:0], e)
	for _, slot := range slots {
		if slot.kind == slotSameScope {
			if c := collateClauseOf(cat, *slot.expr); c != nil {
				return c
			}
		}
	}
	return nil
}

func isRowCall(fc *FuncCall) bool { return fc.Name == "row" && fc.RoutineOID == 0 && fc.Op == nil }
