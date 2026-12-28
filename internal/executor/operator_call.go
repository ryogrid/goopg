package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

func isNullConst(e optimizer.Expr) bool {
	_, ok := e.(*optimizer.NullConst)
	return ok
}

// evalOperatorCall evaluates an operator made by CREATE OPERATOR. done is false
// for one whose function is a built-in that evalFuncCall knows by name.
func evalOperatorCall(x *optimizer.FuncCall, slot SlotView, ctx *Context) (d Datum, done bool, err error) {
	op := x.Op
	if op.Quantifier != "" {
		d, err = evalOperatorArray(x, slot, ctx)
		return d, true, err
	}
	switch {
	case op.Code != parser.OpUnknown && len(x.Args) == 1:
		d, err = evalExprSlot(x.UnaryForm(), slot, ctx)
		return d, true, err
	case op.Code != parser.OpUnknown:
		d, err = evalExprSlot(x.BinaryForm(x.Args[0], x.Args[1]), slot, ctx)
		return d, true, err
	case op.ProcSchema == "":
		if p, ok := builtinProcs[op.Proc]; ok {
			d, err = callBuiltinProc(p, x, slot, ctx)
			return d, true, err
		}
		return Datum{}, false, nil
	}
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		if args[i], err = evalExprSlot(a, slot, ctx); err != nil {
			return Datum{}, true, err
		}
	}
	if op.Strict && slices.ContainsFunc(x.Args, isNullConst) {
		return NullDatum, true, nil // folded by the planner, so not checked
	}
	d, err = callOperatorRoutine(x, args, ctx)
	return d, true, err
}

func callOperatorRoutine(x *optimizer.FuncCall, args []Datum, ctx *Context) (Datum, error) {
	rs := routineRegistry(ctx)
	if rs == nil {
		return Datum{}, &ExecError{Code: "XX000", Message: "no function catalog"}
	}
	r := rs.LookupByOID(x.Op.Proc)
	if r == nil {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(), Message: "function of operator " + x.Op.Name + " does not exist"}
	}
	if err := checkRoutineExecute(ctx, r, r.Name); err != nil {
		return Datum{}, err
	}
	if r.Language == "c" {
		defer ctx.setCallArgs(x.Args)()
	}
	return executeStoredRoutine(x.Op.Types.Apply(r).WithInputCollation(x.Collation), args, ctx, x.Pos())
}

// evalOperatorArray is ExecEvalScalarArrayOp: `x op ANY|ALL (array)`.
func evalOperatorArray(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	left, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	arr, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil || arr.IsNull() {
		return NullDatum, err
	}
	items, err := collectInValues(&optimizer.InExpr{Operand: x.Args[0], List: []optimizer.Expr{x.Args[1]}, Quantified: true}, slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	any := x.Op.Quantifier == "ANY"
	if len(items) == 0 {
		return NewBoolDatum(!any), nil
	}
	if left.IsNull() && x.Op.Strict {
		return NullDatum, nil
	}
	sawNull := false
	for _, it := range items {
		var res Datum
		switch {
		case it.IsNull() && x.Op.Strict:
			res = NullDatum
		default:
			if !it.IsNull() {
				if it, err = evalCast(it, x.Op.Elem, x.Pos(), ctx); err != nil {
					return Datum{}, err
				}
			}
			switch {
			case x.Op.Code != parser.OpUnknown:
				res, err = evalBinary(x.Op.Code, left, it, x.Pos(), ctx)
			case isTextSearchQueryFunc(x.Op.ProcName):
				res, err = callTextSearchQueryFunc(ctx, x.Op.ProcName, x, []Datum{left, it})
			case x.Op.Proc == parsefunc.JSONBContainsProc && x.Op.ProcSchema == "":
				res, err = evalJSONBContains(left, it)
			case x.Op.Proc == parsefunc.JSONBContainedProc && x.Op.ProcSchema == "":
				res, err = evalJSONBContains(it, left)
			case x.Op.ProcSchema == "":
				if p, ok := builtinProcs[x.Op.Proc]; ok {
					if p.typed == nil {
						res, err = p.fn([]Datum{left, it})
					} else {
						one := *x // with an element for the array
						one.Args = []optimizer.Expr{x.Args[0], optimizer.NewCastExpr(x.Pos(), x.Args[1], x.Op.Elem, false)}
						res, err = p.typed(ctx, &one, []Datum{left, it})
					}
					break
				}
				return Datum{}, &ExecError{Code: "0A000", Pos: x.Pos(), Message: "operator " + x.Op.Name + " is not supported with " + x.Op.Quantifier}
			default:
				res, err = callOperatorRoutine(x, []Datum{left, it}, ctx)
			}
			if err != nil {
				return Datum{}, err
			}
		}
		if res.IsNull() {
			sawNull = true
		} else if res.BoolValue() == any {
			return NewBoolDatum(any), nil
		}
	}
	if sawNull {
		return NullDatum, nil
	}
	return NewBoolDatum(!any), nil
}

// overloaded reports whether op has a user-defined namesake.
func (f *plpgsqlFrame) overloaded(op parser.OpCode) bool {
	return f != nil && f.cat != nil && op != parser.OpAnd && op != parser.OpOr && op != parser.OpNot &&
		catalog.UserOperatorNamed(f.cat, op.String())
}
