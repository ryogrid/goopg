package analyzer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// ColumnParams is ParseState.p_post_columnref_hook: names that a query can use
// for its parameters where they name no column. A catalog carries it
// (catalog.SearchPathCatalog.ColumnParams).
type ColumnParams interface {
	// Column is told of a reference that names a column.
	Column(x *parser.ColumnRef)
	// Param reports whether x, which names no column, names a parameter.
	Param(x *parser.ColumnRef) bool
}

func columnParams(cat catalog.Catalog) ColumnParams {
	for cat != nil {
		if c, ok := cat.(interface{ ColumnParameters() any }); ok {
			if p, ok := c.ColumnParameters().(ColumnParams); ok {
				return p
			}
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return nil
		}
		cat = u.Unwrap()
	}
	return nil
}
