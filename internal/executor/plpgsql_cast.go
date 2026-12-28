package executor

import (
	"fmt"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// variableCast is how a value of one type becomes one of another when PL/pgSQL assigns it:
// by expr, by the output and the input function, or not at all.
type variableCast struct {
	expr      optimizer.Expr
	viaIO, ok bool
}

// variableCasts keeps the casts between built-in types, which no DDL changes unless there
// are casts of users.
var variableCasts sync.Map // string -> variableCast

// castVariable is exec_cast_value for two built-in types. done is false if it does not know
// the types.
func castVariable(ctx *Context, v Datum, from, to catalog.Type) (_ Datum, done bool, err error) {
	if v.IsNull() || from.Name == "" || to.Name == "" {
		return v, false, nil
	}
	if from.Name == to.Name && from.IsArray == to.IsArray && len(to.Args) == 0 && len(from.Args) == 0 {
		return v, !strings.HasPrefix(to.Name, "record"), nil
	}
	cat := ctxPlanCatalog(ctx)
	var c variableCast
	if optimizer.HasUserCasts(cat) {
		if c, err = planVariableCast(cat, from, to); err != nil {
			return v, false, err
		}
	} else {
		key := fmt.Sprint(from.Name, from.IsArray, from.Args, to.Name, to.IsArray, to.Args)
		if kept, found := variableCasts.Load(key); found {
			c = kept.(variableCast)
		} else {
			if c, err = planVariableCast(cat, from, to); err != nil {
				return v, false, err
			}
			if c.ok { // else a type of the user, or none
				variableCasts.Store(key, c)
			}
		}
	}
	switch {
	case !c.ok:
		return v, false, nil
	case c.viaIO:
		v, err = typedFieldInput(ctx, to, OutputText(ctx, from, v), 0)
		if err == nil && len(to.Args) > 0 { // the input function has the length too
			v, err = plpgsqlAssignCoerce(v, to, 0, "variable", ctx)
		}
	case c.expr != nil:
		v, err = evalWithCaseTest(ctx, c.expr, v)
	}
	return v, err == nil, err
}

func planVariableCast(cat catalog.Catalog, from, to catalog.Type) (variableCast, error) {
	e, viaIO, ok, err := optimizer.VariableCast(cat, from, to)
	return variableCast{e, viaIO, ok}, planErrorAsExec(err)
}
