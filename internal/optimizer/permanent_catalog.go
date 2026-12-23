package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// permanentCatalog hides the temporary relations from names without a schema.
type permanentCatalog struct {
	catalog.Catalog
}

func (c *permanentCatalog) Unwrap() catalog.Catalog { return c.Catalog }

func (c *permanentCatalog) LookupTable(name parser.ObjectName, dbOid ...uint32) (*catalog.Table, bool) {
	tbl, ok := c.Catalog.LookupTable(name, dbOid...)
	if !ok || !tbl.Temp || name.Schema != "" {
		return tbl, ok
	}
	for _, schema := range searchedSchemas(c.Catalog) {
		if tbl, ok := c.Catalog.LookupTable(parser.ObjectName{Schema: schema, Name: name.Name}, dbOid...); ok && !tbl.Temp {
			return tbl, true
		}
	}
	return nil, false
}

func searchedSchemas(cat catalog.Catalog) []string {
	for {
		if sp, ok := cat.(*catalog.SearchPathCatalog); ok && sp.GetSchemas != nil {
			return append(sp.GetSchemas(), "public")
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return []string{"public"}
		}
		cat = u.Unwrap()
	}
}

// ViewCatalog returns cat for the query of view. The query of a permanent view
// names no temporary relation (isQueryUsingTempRelation makes the view a
// temporary one), so one of the session with the same name is not meant.
func ViewCatalog(cat catalog.Catalog, view *catalog.Table) catalog.Catalog {
	im := inMemoryCat(cat)
	if view.Temp || im == nil || im.TempNamespaceOID(currentTempOwner(cat)) == 0 {
		return cat
	}
	for c := cat; ; {
		if _, ok := c.(*permanentCatalog); ok {
			return cat
		}
		u, ok := c.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return &permanentCatalog{cat}
		}
		c = u.Unwrap()
	}
}
