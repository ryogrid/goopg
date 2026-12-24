package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// argTexts are the arguments of a built-in function or aggregate with the casts that
// parse analysis adds, which get_func_expr and get_agg_expr show. The texts of the
// keys of WITHIN GROUP follow.
func (reg *subPlanReg) argTexts(name string, args, ordered []optimizer.Expr, text func(optimizer.Expr) string) []string {
	var cat catalog.Catalog
	if reg != nil {
		cat = reg.catalog
	}
	types := optimizer.ImplicitArgTypes(cat, name, args, ordered)
	out := make([]string, len(types))
	for i := range out {
		x, isKey := optimizer.Expr(nil), i >= len(args)
		if isKey {
			x = ordered[i-len(args)]
		} else {
			x = args[i]
		}
		out[i] = reg.coercedText(x, types[i], text)
		if isKey && types[i] != "" {
			out[i] = "(" + out[i] + ")" // get_rule_sortgroupclause
		}
	}
	return out
}

// coercedText is the text of x coerced to typ; "" is no coercion.
func (reg *subPlanReg) coercedText(x optimizer.Expr, typ string, text func(optimizer.Expr) string) string {
	if c, ok := x.(*optimizer.CastExpr); ok && !c.Explicit && c.Typmod == 0 {
		if _, isConst := constCastText(c); isConst {
			return text(x)
		}
		if typ == "" {
			typ = c.TargetType
		}
		x = c.Operand
	}
	if typ == "" {
		return text(x)
	}
	if reg != nil && reg.constant != nil {
		t := catalog.Type{Name: typ}
		t.Name, t.IsArray = strings.CutSuffix(typ, "[]")
		if s, ok := reg.constant(x, t); ok {
			return s
		}
	}
	label := builtinTypeLabel(typ)
	if lit, ok := coercibleLiteral(x); ok {
		if s, ok := castLiteralConstText(lit, strings.ToLower(typ), 0, label); ok {
			return s
		}
	}
	return "(" + text(x) + ")::" + label
}
