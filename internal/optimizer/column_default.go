package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// ColumnDefault is build_column_default for column i of tbl: its DEFAULT, or
// that of the domain it is of. It is nil for a generated column, and for a
// serial or identity column, whose value comes from its sequence.
func ColumnDefault(cat catalog.Catalog, tbl *catalog.Table, i int) parser.Expr {
	c := &tbl.Columns[i]
	if c.DefaultExpr != nil || c.DeclaredTypeName == "" || c.Dropped || c.GeneratedAlways || c.IdentityColumn || catalog.IsSerialTypeName(c.Type.Name) {
		return c.DefaultExpr
	}
	if d, array := columnDomain(cat, tbl, *c); d != nil && !array {
		return d.Default
	}
	return nil
}
