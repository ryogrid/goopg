package analyzer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// ColumnParams is ParseState.p_post_columnref_hook: names that a query can use
// for its parameters where they name no column. A catalog carries it
// (catalog.SearchPathCatalog.ColumnParams).
type ColumnParams interface {
	// Column is told of a reference that names a column.
	Column(x *parser.ColumnRef)
	// Ambiguous is told of one that names several columns, which is an error.
	Ambiguous(x *parser.ColumnRef)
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

// RowFunctions is told of the references `relation.name` that are the calls
// name(relation.*). A wrapper of the catalog implements it.
type RowFunctions interface {
	RowFunction(x *parser.ColumnRef)
}

// isRowFunction reports whether x, which names no column of t, is a call.
func isRowFunction(cat catalog.Catalog, t *catalog.Table, x *parser.ColumnRef) bool {
	if cat == nil || !parsefunc.NewCatalog(cat).RowFunction(t, x.Column) {
		return false
	}
	for u := cat; u != nil; {
		if f, ok := u.(RowFunctions); ok {
			f.RowFunction(x)
			break
		}
		w, ok := u.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			break
		}
		u = w.Unwrap()
	}
	return true
}
