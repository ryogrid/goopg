package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// EvalExecuteParam is the value of the argument e of EXECUTE for a parameter of
// the type target. ok is false if no assignment cast leads from the type of e,
// which is from, to it (EvaluateParams in prepare.c).
func EvalExecuteParam(ctx *Context, e parser.Expr, target string) (v Datum, from catalog.Type, ok bool, err error) {
	target, isArray := strings.CutSuffix(strings.TrimSpace(target), "[]")
	if i := strings.IndexByte(target, '('); i >= 0 {
		target = strings.TrimSpace(target[:i])
	}
	switch target {
	case "char", "character":
		target = "bpchar" // a parameter has no length
	case "float":
		target = "float8"
	}
	if target != `"char"` {
		target = strings.Trim(target, `"`)
	}
	switch c := e.(type) {
	case *parser.NullConst:
		// EvaluateParams coerces NULL to the parameter's type too, so a
		// domain's NOT NULL (or a CHECK that refuses NULL) applies
		// (M0150-0113).
		v, _, err = coerceDomains(ctx, NullDatum, catalog.Type{Name: target, IsArray: isArray}, false, c.Pos())
		return v, from, true, err
	case *parser.StringConst:
		v, err = CoerceParamToDeclaredType(NewStringDatum(c.Value), target+arraySuffix(isArray), ctx)
		if ee, isExec := err.(*ExecError); isExec && ee.Pos == 0 {
			ee.Pos = c.Pos()
		}
		return v, from, true, err
	case *parser.IntegerConst:
		if isInt4Type(target) && !isArray && int64(int32(c.Value)) == c.Value {
			return NewIntDatum(c.Value), from, true, nil
		}
	}
	if err := optimizer.CheckExecuteParam(e, ctxPlanCatalog(ctx)); err != nil {
		return NullDatum, from, false, err
	}
	v, from, err = evalExprViaSQL(castRowAssigned(e, catalog.Type{Name: target, IsArray: isArray}, ctx), ctx)
	if err != nil {
		return NullDatum, from, false, err
	}
	if name, suffix := strings.CutSuffix(from.Name, "[]"); suffix {
		from.Name, from.IsArray = name, true
	}
	if from.Name == "" || strings.EqualFold(from.Name, "unknown") {
		v, err = CoerceParamToDeclaredType(v, target+arraySuffix(isArray), ctx)
		return v, from, true, err
	}
	if optimizer.HasUserCasts(ctxPlanCatalog(ctx)) {
		if out, done, err := userCast(ctx, v, from, catalog.Type{Name: target, IsArray: isArray}, parsefunc.CoerceAssignment); done || err != nil {
			return out, from, true, err
		}
	}
	if !assignableParam(ctx, from, catalog.Type{Name: target, IsArray: isArray}) {
		from.Name = catalog.ArgTypeDisplayAlias(from.Name) + arraySuffix(from.IsArray)
		return NullDatum, from, false, nil
	}
	x := &optimizer.CastExpr{Operand: &optimizer.ColumnRef{Name: "?column?", Type: from},
		TargetType: target + arraySuffix(isArray), SourceType: from.Name + arraySuffix(from.IsArray)}
	v, err = evalCastValue(ctx, x, v)
	return v, from, true, err
}

func arraySuffix(isArray bool) string {
	if isArray {
		return "[]"
	}
	return ""
}

// assignableParam is can_coerce_type with COERCION_ASSIGNMENT.
func assignableParam(ctx *Context, from, to catalog.Type) bool {
	c := functionCatalog(ctx)
	s, t := c.TypeOID(from), c.TypeOID(to)
	if s == 0 || t == 0 {
		return true // the cast decides
	}
	return c.CanCoerceType([]uint32{s}, []uint32{t}, parsefunc.CoerceAssignment)
}
