package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// WithParamValues is cat for a custom plan: the parameters of ctx with a declared
// type become constants. One whose value has no text stays a parameter.
func WithParamValues(ctx *Context, cat catalog.Catalog) catalog.Catalog {
	sp, ok := cat.(*catalog.SearchPathCatalog)
	if !ok || len(sp.ParamTypes) == 0 {
		return cat
	}
	cp, types, params := *sp, sp.ParamTypes, ctx.Params
	cp.ParamValueOf = func(n int) *catalog.ParamValue {
		if n < 1 || n > min(len(params), len(types)) || types[n-1].Name == "" || types[n-1].Name == optimizer.UnknownTypeName {
			return nil
		}
		if params[n-1].IsNull() {
			return &catalog.ParamValue{Null: true}
		}
		text, err := ForeignOutput(ctx, types[n-1], params[n-1])
		if err != nil {
			return nil
		}
		return &catalog.ParamValue{Text: text}
	}
	return &cp
}
