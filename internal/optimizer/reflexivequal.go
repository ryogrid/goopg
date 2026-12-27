package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// foldWhere is foldQualConstants for the condition of a WHERE clause or an inner
// join: `x = x` becomes `x IS NOT NULL` there, as in process_equivalence
// (equivclass.c), which has the better estimate.
func foldWhere(e Expr, cat catalog.Catalog) (Expr, error) {
	e, err := foldQualConstants(e, cat)
	if err != nil || e == nil {
		return e, err
	}
	return reflexiveToNotNull(e, cat, func(Expr) bool { return true }), nil
}

// reflexiveToNotNull does it for the conjuncts of e that allowed accepts.
func reflexiveToNotNull(e Expr, cat catalog.Catalog, allowed func(Expr) bool) Expr {
	conjuncts, changed := flattenAndConjuncts(e), false
	for i, c := range conjuncts {
		b, ok := c.(*BinaryOp)
		if !ok || b.Op != parser.OpEq || b.NoMerge || !hasBtreeEquality(cat, exprType(b.Left)) || !exprEqual(b.Left, b.Right) ||
			!allowed(c) || !readsColumn(b.Left) || targetIsVolatile(b.Left, cat) {
			continue
		}
		conjuncts[i], changed = &IsNullExpr{pos: b.pos, Operand: b.Left, Negated: true}, true
	}
	if !changed {
		return e
	}
	return andConjuncts(conjuncts)
}

// readsColumn is false for a pseudoconstant condition, which check_mergejoinable
// leaves alone.
func readsColumn(e Expr) bool {
	found := false
	visitColumnRefNodes(e, func(*ColumnRef) { found = true }, func() {})
	return found
}

// hasBtreeEquality tells whether "=" of a type is that of a btree family
// (op_mergejoinable). It is not for box or xid; those of rows are left alone, as
// IS NOT NULL looks into a row.
func hasBtreeEquality(cat catalog.Catalog, t catalog.Type) bool {
	c := parsefunc.NewCatalog(cat)
	oid := c.TypeOID(t)
	if oid == 0 || c.IsRowType(oid) {
		return false
	}
	_, _, _, ok := c.SortOperators(oid)
	return ok
}
