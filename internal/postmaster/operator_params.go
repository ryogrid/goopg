package postmaster

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/misc"
)

// inferOperatorParams gives a $n operand of a user-defined operator the type
// the operator is declared with (variable_coerce_param_hook).
func inferOperatorParams(cat catalog.Catalog, call *parser.FuncCall, colType map[string]string, types []string) {
	if optimizer.ResolveOperator == nil {
		return
	}
	args := make([]optimizer.Expr, len(call.Args))
	open := make([]int, len(call.Args))
	for i, a := range call.Args {
		switch x := a.(type) {
		case *parser.ColumnRef:
			t := colType[strings.ToLower(x.Column)]
			if t == "" {
				return
			}
			args[i] = &optimizer.ColumnRef{Name: x.Column, Type: catalog.Type{Name: t}}
		case *parser.ParamRef:
			if t := types[x.Number-1]; t != "" && t != "unknown" {
				args[i] = &optimizer.ColumnRef{Type: catalog.Type{Name: t}}
			} else {
				args[i], open[i] = &optimizer.NullConst{}, x.Number
			}
		default:
			return
		}
	}
	r, err := optimizer.ResolveOperator(cat, 0, *call.Operator, args)
	if err != nil || r.Builtin {
		return
	}
	for i, n := range open {
		if n > 0 && r.Coerce[i] != "" {
			types[n-1] = normResultType(r.Coerce[i])
		}
	}
}

// operatorSearchPath is search_path as operators see it: unlike table lookup
// it does not fall back to public.
func operatorSearchPath(sess *misc.SessionRegistry) []string {
	_, eff, ok := sess.Get("search_path")
	if !ok {
		return []string{"public"}
	}
	var out []string
	for _, raw := range strings.Split(eff, ",") {
		if s := strings.Trim(strings.TrimSpace(raw), `"' `); s != "" && s != "$user" {
			out = append(out, s)
		}
	}
	return out
}
