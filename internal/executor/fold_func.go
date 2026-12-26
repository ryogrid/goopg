package executor

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

func init() {
	optimizer.EvalConstFunc = foldConstFuncCall
	optimizer.EvalConst = evalConst
	optimizer.CheckRegLiteral = checkRegLiteral
}

func checkRegLiteral(session optimizer.FdwSession, typ, text string) *optimizer.PlanError {
	ctx, ok := session.(*Context)
	if !ok || !isRegIdentifierTypeName(typ) {
		return nil
	}
	_, err := regIdentifierInput(NewStringDatum(text), typ, ctx, 0)
	ee, ok := err.(*ExecError)
	if !ok {
		return nil
	}
	return &optimizer.PlanError{Code: ee.Code, Message: ee.Message, Detail: ee.Detail, Hint: ee.Hint}
}

// foldConstFuncCall is the planner's function folding (optimizer.EvalConstFunc,
// M0146-0123): evaluate_function (clauses.c) runs an immutable built-in over
// constant arguments at plan time, through the same evalFuncCall dispatch a
// row would use, so the folded value is exactly the run-time value. The call
// is IMMUTABLE by the caller's pg_proc check, so it reads no snapshot, clock
// or session state and a bare Context suffices; a panic or an error leaves
// the call unfolded for run time. Only Datums that round-trip exactly
// through resultType's literal node are returned.
func foldConstFuncCall(fc *optimizer.FuncCall, resultType string) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			text, ok = "", false
		}
	}()
	d, err := evalFuncCall(fc, nil, &Context{CmdID: storage.InvalidCommandId})
	if err != nil || d.IsNull() {
		return "", false
	}
	switch resultType {
	case "int2", "int4", "int8":
		if d.Kind == KindInt {
			return strconv.FormatInt(d.Int, 10), true
		}
	case "numeric":
		switch d.Kind {
		case KindNumeric:
			return numericText(d), true
		case KindInt:
			return strconv.FormatInt(d.Int, 10), true
		}
	case "bool":
		if d.Kind == KindBool {
			return strconv.FormatBool(d.BoolValue()), true
		}
	case "text", "varchar":
		if d.Kind == KindString {
			return d.StringValue(), true
		}
	}
	return "", false
}

// evalConst is optimizer.EvalConst. A value becomes a literal only if that literal
// reads back as the same value, under other settings too.
func evalConst(cat catalog.Catalog, e optimizer.Expr, typ catalog.Type, user bool) (out optimizer.Expr, err error) {
	defer func() {
		if recover() != nil {
			out, err = nil, nil
		}
	}()
	ctx := planningContext(cat)
	if user {
		sess, ok := optimizer.FdwSessionOf(cat).(*Context)
		if !ok {
			return nil, nil
		}
		cp := *sess
		ctx = &cp
	}
	v, err := evalExprSlot(e, nil, ctx)
	if err != nil {
		ee, ok := err.(*ExecError)
		if user || !ok || !strings.HasPrefix(ee.Code, "22") {
			return nil, nil // it fails when it is reached
		}
		pos := 0 // only the input function of a literal has one
		if c, ok := e.(*optimizer.CastExpr); ok {
			if lit, ok := c.Operand.(*optimizer.StringConst); ok && lit.IsUntyped() {
				pos = lit.Pos()
			}
		}
		return nil, &optimizer.PlanError{Code: ee.Code, Message: ee.Message, Detail: ee.Detail, Hint: ee.Hint, Context: ee.Context, Pos: pos}
	}
	return constOf(ctx, cat, optimizer.ExprStartPos(e), typ, v), nil
}

// settingFreeText reports a type whose text is written and read alike under any
// settings. A numeric can be more than one kind of Datum, but the text is exact.
func settingFreeText(typ catalog.Type) bool {
	if typ.IsArray {
		return false
	}
	switch typ.Name {
	case "bool", "int2", "int4", "int8", "numeric", "text", "varchar", "bpchar":
		return true
	}
	return false
}

// constOf is the literal that reads back as v under any settings, or nil.
func constOf(ctx *Context, cat catalog.Catalog, pos int, typ catalog.Type, v Datum) optimizer.Expr {
	name := typ.Name
	if typ.IsArray {
		name += "[]"
	}
	if v.IsNull() {
		return optimizer.NewTypedConst(pos, name, "", true)
	}
	if settingFreeText(typ) {
		text := OutputText(ctx, typ, v)
		out := optimizer.NewTypedConst(pos, name, text, false)
		again, err := evalExprSlot(out, nil, ctx)
		if err != nil || !foldedValuesIdentical(v, again) && (typ.Name != "numeric" || OutputText(ctx, typ, again) != text) {
			return nil
		}
		return out
	}
	iso := *ctx
	iso.GetSetting = func(name string) (string, bool) {
		switch name {
		case "datestyle":
			return "ISO, MDY", true
		case "timezone":
			return timeZoneFromCtx(ctx), true
		}
		return "", false
	}
	if typ.Name == "tsquery" && v.Kind == KindString && v.StringValue() == "" {
		return nil // reading an empty query gives a NOTICE
	}
	out := optimizer.NewTypedConst(pos, name, OutputText(&iso, typ, v), false)
	for _, c := range []*Context{ctx, {CmdID: storage.InvalidCommandId, Catalog: ctx.Catalog, PlanCatalog: cat, CurrentDatabaseOid: ctx.CurrentDatabaseOid}} {
		again, err := evalExprSlot(out, nil, c)
		if err != nil {
			return nil
		}
		if typ.Name == "float8" || typ.Name == "float4" {
			// These have more than one kind of Datum; the text is exact.
			if OutputText(&iso, typ, again) != OutputText(&iso, typ, v) {
				return nil
			}
		} else if !foldedValuesIdentical(v, again) {
			return nil
		}
	}
	return out
}
