package optimizer

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// newParam is the expression for $n: a constant of the parameter's type if this is
// a custom plan, which is what eval_const_expressions makes of a Param with a
// value. It has the type from the start, so operators are chosen as for the
// parameter and not as for a literal of unknown type.
func newParam(x *parser.ParamRef, cat catalog.Catalog) Expr {
	if x.Number < 0 {
		return planStateOf(cat).values[-x.Number-1]
	}
	typ := paramType(cat, x.Number)
	if v := paramValue(cat, x.Number); v != nil && typ.Name != "" && typ.Name != UnknownTypeName {
		return typedConst(x.Pos(), internalTypeName(typ), v)
	}
	return &ParamRef{pos: x.Pos(), Number: x.Number, Type: typ}
}

func paramValue(cat catalog.Catalog, n int) *catalog.ParamValue {
	type carrier interface {
		ParamValue(n int) *catalog.ParamValue
	}
	type unwrapper interface{ Unwrap() catalog.Catalog }
	for cat != nil {
		if c, ok := cat.(carrier); ok {
			return c.ParamValue(n)
		}
		u, ok := cat.(unwrapper)
		if !ok {
			break
		}
		cat = u.Unwrap()
	}
	return nil
}

// internalTypeName is t with the name of pg_type for a type that has a keyword.
func internalTypeName(t catalog.Type) catalog.Type {
	if name, ok := strings.CutSuffix(t.Name, "[]"); ok && !t.IsArray {
		t.Name, t.IsArray = name, true
	}
	switch t.Name {
	case "smallint":
		t.Name = "int2"
	case "int", "integer":
		t.Name = "int4"
	case "bigint":
		t.Name = "int8"
	case "decimal":
		t.Name = "numeric"
	case "real":
		t.Name = "float4"
	case "double precision", "float":
		t.Name = "float8"
	case "boolean":
		t.Name = "bool"
	case "character varying":
		t.Name = "varchar"
	case "character":
		t.Name = "bpchar"
	case "time without time zone":
		t.Name = "time"
	case "time with time zone":
		t.Name = "timetz"
	case "timestamp without time zone":
		t.Name = "timestamp"
	case "timestamp with time zone":
		t.Name = "timestamptz"
	case "bit varying":
		t.Name = "varbit"
	}
	return t
}

// typedConst is a Const of type typ.
func typedConst(pos int, typ catalog.Type, v *catalog.ParamValue) Expr {
	if v.Null {
		return &NullConst{pos: pos, Type: typ}
	}
	if !typ.IsArray {
		switch typ.Name {
		case "int4", "int8":
			if n, err := strconv.ParseInt(v.Text, 10, 64); err == nil {
				return &IntegerConst{pos: pos, Value: n, Wide: typ.Name == "int8"}
			}
		case "bool":
			return &BooleanConst{pos: pos, Value: v.Text == "t"}
		case "numeric":
			// As in the statement; the others are printed with their type.
			if whole, fraction, ok := strings.Cut(v.Text, "."); ok && isDigits(whole) && isDigits(fraction) {
				return &NumericConst{pos: pos, Value: v.Text}
			}
			return &TypedStringLit{pos: pos, Type: typ.Name, Value: v.Text}
		case "text":
			return &StringConst{pos: pos, Value: v.Text, Type: typ}
		case "int2", "oid", "float4", "float8", "varchar", "bpchar", "name", "date", "time", "timetz", "timestamp", "timestamptz":
			return &TypedStringLit{pos: pos, Type: typ.Name, Value: v.Text}
		}
	}
	target := typ.Name
	if typ.IsArray {
		target = arrayNameOf(typ)
	}
	return &CastExpr{pos: pos, Operand: &StringConst{pos: pos, Value: v.Text, Type: unknownType()}, TargetType: target, SourceType: UnknownTypeName, Explicit: true}
}

// isConstOfType reports a constant that a cast to typ leaves alone. An untyped
// literal is not one: the cast calls the input function.
func isConstOfType(e Expr, typ string) bool {
	var have string
	switch x := e.(type) {
	case *IntegerConst, *BooleanConst:
		have = exprType(e).Name
	case *StringConst:
		have = x.Type.Name
	case *TypedStringLit:
		have = x.Type
	case *NullConst:
		have = x.Type.Name
	}
	return have != "" && have != UnknownTypeName && have == internalTypeName(catalog.Type{Name: typ}).Name
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}
