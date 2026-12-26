package rexpr

import (
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// operatorCall is an operator the planner has already looked up.
func (r *resolver) operatorCall(x *optimizer.FuncCall) Node {
	o := r.c.Oper(x.Op.OID)
	if o == nil {
		parsefunc.Fail("operator " + x.Op.Name)
	}
	args := r.exprs(x.Args)
	if x.Op.Quantifier != "" {
		return r.scalarArrayOpExpr(o, x.Op.Quantifier == "ANY", args[0], args[1])
	}
	if o.Kind == 'l' {
		return r.opExpr(o, []uint32{o.Right}, args...)
	}
	return r.opExpr(o, []uint32{o.Left, o.Right}, args...)
}
