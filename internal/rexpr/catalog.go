// Package rexpr turns goopg's planner expressions into PostgreSQL's analysed
// expression trees: every operator, function, type and collation resolved to
// its OID, with the coercions parse analysis would insert. Whether an
// expression may run on a remote server, and how it is spelled there, depends
// on exactly those properties (docs/design/postgres-fdw/07).
//
// Whatever cannot be resolved with certainty fails to resolve; the caller then
// evaluates the expression locally.
package rexpr

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// Catalog answers resolution's catalog lookups.
type Catalog struct {
	*parsefunc.Catalog
	cat catalog.Catalog
}

// NewCatalog wraps a session's catalog. A nil cat knows only built-in objects.
func NewCatalog(cat catalog.Catalog) *Catalog {
	return &Catalog{Catalog: parsefunc.NewCatalog(cat), cat: cat}
}
