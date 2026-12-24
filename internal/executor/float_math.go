package executor

import (
	"math"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/libm"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// evalFloatMath is sqrt, exp, ln, log and power for float8 (float.c).
func evalFloatMath(name string, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	in := make([]float64, len(x.Args))
	null := false
	for i, a := range x.Args {
		v, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		if v.IsNull() {
			null = true
			continue
		}
		f, err := strconv.ParseFloat(v.Format(), 64)
		if err != nil && !math.IsInf(f, 0) {
			return NullDatum, &ExecError{Code: "22P02", Message: "invalid input syntax for type double precision: \"" + v.Format() + "\""}
		}
		in[i] = floatOperand(a, f)
	}
	if null {
		return NullDatum, nil
	}
	r, err := floatMath(name, in)
	if err != nil {
		return NullDatum, err
	}
	return floatTextDatum(PGFloatOut(r, 64)), nil
}

// floatMath is dsqrt, dexp, dlog1, dlog10 and dpow.
func floatMath(name string, in []float64) (float64, error) {
	log := func(f float64) error {
		switch {
		case f == 0:
			return &ExecError{Code: "2201E", Message: "cannot take logarithm of zero"}
		case f < 0:
			return &ExecError{Code: "2201E", Message: "cannot take logarithm of a negative number"}
		}
		return nil
	}
	var r float64
	switch name {
	case "sqrt":
		if in[0] < 0 {
			return 0, &ExecError{Code: "2201F", Message: "cannot take square root of a negative number"}
		}
		r = math.Sqrt(in[0])
	case "exp":
		r = libm.Exp(in[0])
	case "ln":
		if err := log(in[0]); err != nil {
			return 0, err
		}
		r = libm.Log(in[0])
	case "log", "log10":
		for _, f := range in {
			if err := log(f); err != nil {
				return 0, err
			}
		}
		if len(in) == 1 {
			r = libm.Log10(in[0])
			break
		}
		if in[0] == 1 {
			return 0, &ExecError{Code: "22012", Message: "division by zero"}
		}
		r = libm.Log(in[1]) / libm.Log(in[0])
	default:
		var err *ExecError
		if r, err = dpow(in[0], in[1], 0); err != nil {
			return 0, err
		}
	}
	finite := true
	for _, f := range in {
		finite = finite && !math.IsInf(f, 0)
	}
	if math.IsInf(r, 0) && finite {
		return 0, errFloatOverflow
	}
	if r == 0 && finite && (name == "exp" || (name == "power" || name == "pow") && in[0] != 0) {
		return 0, errFloatUnderflow
	}
	return r, nil
}

// isFloatNegation tells whether x is float8um or float4um.
func isFloatNegation(x *optimizer.UnaryOp) bool {
	return x.Op == parser.OpUnaryNeg && isFloatResultType(optimizer.ExprType(x.Operand).Name)
}

func negateFloat(d Datum, pos int) (Datum, error) {
	if (d.Kind == KindInt || d.Kind == KindNumeric) && d.Int == 0 && d.Flags == 0 {
		return negativeZero, nil
	}
	r, err := evalUnary(parser.OpUnaryNeg, d, pos)
	r.Flags |= d.Flags & flagFloatExp
	return r, err
}

// floatOperand is f, the value of e read from its text, as the float8 operators
// get it: a real is widened from its four bytes, not from its shortest text.
func floatOperand(e optimizer.Expr, f float64) float64 {
	if isRealType(optimizer.ExprType(e).Name) {
		return float64(float32(f))
	}
	return f
}

func isRealType(name string) bool {
	return strings.EqualFold(name, "real") || strings.EqualFold(name, "float4")
}

var (
	errFloatOverflow  = &ExecError{Code: "22003", Message: "value out of range: overflow"}
	errFloatUnderflow = &ExecError{Code: "22003", Message: "value out of range: underflow"}
)

// checkFloatRange is the test at the end of float8_pl, _mi, _mul and _div.
func checkFloatRange(op parser.OpCode, l, r, result float64) error {
	switch {
	case math.IsInf(result, 0) && !math.IsInf(l, 0) && !math.IsInf(r, 0):
		return errFloatOverflow
	case result == 0 && l != 0 && (op == parser.OpMul && r != 0 || op == parser.OpDiv && !math.IsInf(r, 0)):
		return errFloatUnderflow
	}
	return nil
}

// floatDecimalDigits is FLT_DIG or DBL_DIG, 0 for another type.
func floatDecimalDigits(typ string) int {
	switch floatAggInput(typ) {
	case isFloat4:
		return 6
	case isFloat8:
		return 15
	}
	return 0
}

// castFloatToNumber is the cast of the float d, which prints with digits digits,
// to numeric (float8_numeric) or an integer type (dtoi4, which rounds half to
// even). ok is false for another type.
func castFloatToNumber(d Datum, target string, digits, pos int) (out Datum, ok bool, err error) {
	var limit float64
	var name string
	switch strings.ToLower(target) {
	case "numeric", "decimal":
	case "int2", "smallint":
		limit, name = 1<<15, "smallint"
	case "int4", "integer", "int":
		limit, name = 1<<31, "integer"
	case "int8", "bigint":
		limit, name = 1<<63, "bigint"
	default:
		return d, false, nil
	}
	f, ok := floatAggValue(d, isFloat8)
	if !ok {
		return d, false, nil
	}
	if digits == 6 {
		f = float64(float32(f)) // d is the shortest text of the float4
	}
	if name != "" {
		f = math.RoundToEven(f)
		if !(f >= -limit && f < limit) {
			return Datum{}, true, &ExecError{Code: "22003", Message: name + " out of range"}
		}
		return NewIntDatum(int64(f)), true, nil
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return d, false, nil
	}
	m, scale, err := parseNumeric(strconv.FormatFloat(f, 'g', digits, 64))
	if err != nil {
		return Datum{}, true, &ExecError{Code: "22P02", Pos: pos, Message: err.Error()}
	}
	return newNumeric(m, int(scale)), true, nil
}

// floatAggDatum is a float8 that an aggregate or window function returns.
func floatAggDatum(f float64) Datum {
	return floatTextDatum(PGFloatOut(f, 64))
}
