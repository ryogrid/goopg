package executor

import (
	"github.com/goopg/goopg/internal/catalog"
)

// restrictSearchPath is RestrictSearchPath: a function that maintenance work calls sees
// pg_catalog only. The names of an expression that PostgreSQL has as a tree must be
// looked up before, or through withFixedPath.
func restrictSearchPath(ctx *Context) (restore func(), err error) {
	if ctx.PushFunctionConfig == nil {
		return func() {}, nil
	}
	restore, err = ctx.PushFunctionConfig([]string{"search_path=pg_catalog, pg_temp"})
	if err != nil {
		return nil, execErrorFromGUCError(0, err)
	}
	return restore, nil
}

// withFixedPath is cat with the search path of now.
func withFixedPath(cat catalog.Catalog) catalog.Catalog {
	sp, ok := cat.(*catalog.SearchPathCatalog)
	if !ok {
		return cat
	}
	fixed := func(get func() []string) func() []string {
		if get == nil {
			return nil
		}
		path := get()
		return func() []string { return path }
	}
	c := *sp
	c.GetSchemas, c.OperatorSchemas = fixed(sp.GetSchemas), fixed(sp.OperatorSchemas)
	return &c
}
