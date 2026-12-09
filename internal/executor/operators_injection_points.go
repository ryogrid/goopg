package executor

import (
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/injection"
)

// evalInjectionPoints implements the injection_points test module's SQL
// functions (src/test/modules/injection_points/injection_points--1.0.sql):
// injection_points_attach(name, action), injection_points_detach(name) and
// injection_points_wakeup(name), all RETURNS void and STRICT. Their errors
// are elog(ERROR) in PG, so they carry XX000. M0149-0079a.
func evalInjectionPoints(name string, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args := make([]string, len(x.Args))
	for i, a := range x.Args {
		v, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		if v.IsNull() {
			return NullDatum, nil // STRICT
		}
		args[i] = v.StringValue()
	}
	var err error
	switch name {
	case "injection_points_attach":
		if len(args) != 2 {
			return NullDatum, &ExecError{Code: "42883", Pos: x.Pos(), Message: "function injection_points_attach requires two arguments"}
		}
		err = injection.Attach(args[0], args[1])
	case "injection_points_detach":
		if len(args) != 1 {
			return NullDatum, &ExecError{Code: "42883", Pos: x.Pos(), Message: "function injection_points_detach requires one argument"}
		}
		err = injection.Detach(args[0])
	case "injection_points_wakeup":
		if len(args) != 1 {
			return NullDatum, &ExecError{Code: "42883", Pos: x.Pos(), Message: "function injection_points_wakeup requires one argument"}
		}
		err = injection.Wakeup(args[0])
	}
	if err != nil {
		return NullDatum, &ExecError{Code: "XX000", Message: err.Error()}
	}
	return NullDatum, nil
}
