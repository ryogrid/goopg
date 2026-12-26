package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// formatSubscripts is printSubscripts of ruleutils.c; those of a slice are pairs.
func formatSubscripts(subs []optimizer.Expr, slice bool, reg *subPlanReg, qualify bool) string {
	var b strings.Builder
	bound := func(e optimizer.Expr) string {
		if c, ok := e.(*optimizer.NullConst); ok && c.Type.Name == "" {
			return "" // left out
		}
		s := formatExprQual(e, reg, qualify)
		if _, ok := e.(*optimizer.StringConst); ok && !strings.HasSuffix(s, "::text") {
			s += "::text" // of hstore and jsonb
		}
		return s
	}
	for i := 0; i < len(subs); i++ {
		if !slice {
			b.WriteString("[" + bound(subs[i]) + "]")
		} else if i+1 < len(subs) {
			b.WriteString("[" + bound(subs[i]) + ":" + bound(subs[i+1]) + "]")
			i++
		}
	}
	return b.String()
}

// formatPartAssign prints an assignment to a part of a column: a FieldStore only by its
// new values, a SubscriptingRef with the path to the part (processIndirection).
func formatPartAssign(x *optimizer.FuncCall, reg *subPlanReg, qualify bool) (string, bool) {
	switch x.Name {
	case "field_store":
		var vals []string
		for {
			vals = append([]string{formatExprQual(x.Args[1], reg, qualify)}, vals...)
			next, ok := x.Args[0].(*optimizer.FuncCall)
			if !ok || next.Name != "field_store" {
				break
			}
			x = next
		}
		if len(vals) == 1 {
			return vals[0], true
		}
		return "ROW(" + strings.Join(vals, ", ") + ")", true
	case "array_assign_subscript", "array_assign_slice", "jsonb_assign_subscript", optimizer.HstoreAssignFunc:
	default:
		return "", false
	}
	if _, ok := x.Args[0].(*optimizer.CaseTestExpr); ok { // inside a FieldStore
		return formatExprQual(x.Args[1], reg, qualify), true
	}
	out := formatExprQual(x.Args[0], reg, qualify)
	if _, isVar := x.Args[0].(*optimizer.ColumnRef); !isVar {
		out = "(" + out + ")"
	}
	var node optimizer.Expr = x
	for {
		f, ok := node.(*optimizer.FuncCall)
		if !ok {
			if c, isCast := node.(*optimizer.CastExpr); isCast { // of a domain
				f, ok = c.Operand.(*optimizer.FuncCall)
			}
		}
		if !ok {
			break
		}
		switch f.Name {
		case "field_store":
			name, _ := f.Args[4].(*optimizer.StringConst)
			out += "." + pgQuoteIdent(name.Value)
		case "array_assign_subscript", "jsonb_assign_subscript", optimizer.HstoreAssignFunc:
			out += formatSubscripts(f.Args[2:], false, reg, qualify)
		case "array_assign_slice":
			out += formatSubscripts(f.Args[2:], true, reg, qualify)
		default:
			ok = false
		}
		if !ok {
			break
		}
		node = f.Args[1]
	}
	if out += " := " + formatExprQual(node, reg, qualify); x.Name == optimizer.HstoreAssignFunc {
		if _, ok := node.(*optimizer.StringConst); ok {
			out += "::text"
		}
	}
	return out, true
}
