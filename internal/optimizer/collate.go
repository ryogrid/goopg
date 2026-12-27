package optimizer

import (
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
	return &CollateExpr{pos: x.Pos(), Operand: operand, CollationName: x.CollationName, Implicit: x.Implicit}, nil
}
