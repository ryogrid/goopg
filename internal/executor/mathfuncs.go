package executor

import (
	"math"
	"math/big"
	"strconv"

	"github.com/goopg/goopg/internal/libm"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// The mathematical functions of float.c, numeric.c and int.c. The planner has
// cast the arguments to the types of the overload that it chose.

func evalMathCall(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	switch m := x.Math; {
	case m.Proc != 0:
		return callBuiltinProc(builtinProcs[m.Proc], x, slot, ctx)
	case m.CastFrom != "":
		return evalExprSlot(x.CastForm(), slot, ctx)
	case m.Operator != parser.OpUnknown:
		return evalExprSlot(x.OperatorForm(), slot, ctx)
	}
	var buf [4]Datum
	args := buf[:len(x.Args)]
	null := false
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		args[i] = d
		null = null || d.IsNull()
	}
	if null {
		return NullDatum, nil
	}
	name, typ := x.Math.Name, "float8"
	if len(x.Math.Args) > 0 {
		typ = x.Math.Args[0]
	}
	switch typ {
	case "int2", "int4", "int8":
		return integerMath(name, typ, args)
	case "numeric":
		return numericFunction(name, args)
	}
	if name == "width_bucket" {
		return widthBucketFloat(args)
	}
	var inBuf [4]float64
	in := inBuf[:len(args)]
	for i, d := range args {
		f, err := strconv.ParseFloat(d.Format(), 64)
		if err != nil && !math.IsInf(f, 0) {
			return NullDatum, &ExecError{Code: "22P02", Message: "invalid input syntax for type double precision: \"" + d.Format() + "\""}
		}
		in[i] = f
	}
	if typ == "float4" { // abs
		return floatTextDatum(PGFloatOut(math.Abs(in[0]), 32)), nil
	}
	r, err := floatFunction(name, in)
	if err != nil {
		return NullDatum, err
	}
	return floatTextDatum(PGFloatOut(r, 64)), nil
}

// integerMath is abs, mod, gcd, lcm and factorial of integers of a type.
func integerMath(name, typ string, args []Datum) (Datum, error) {
	lowest, outOfRange := int64(math.MinInt64), "bigint out of range"
	switch typ {
	case "int2":
		lowest, outOfRange = math.MinInt16, "smallint out of range"
	case "int4":
		lowest, outOfRange = math.MinInt32, "integer out of range"
	}
	result := func(abs uint64) (Datum, error) {
		if abs > uint64(-(lowest + 1)) {
			return NullDatum, &ExecError{Code: "22003", Message: outOfRange}
		}
		return NewIntDatum(int64(abs)), nil
	}
	a := args[0].Int
	switch name {
	case "abs":
		return result(int64ToAbsUint64(a))
	case "factorial":
		return factorial(a)
	}
	b := args[1].Int
	if name == "mod" {
		if b == 0 {
			return NullDatum, &ExecError{Code: "22012", Message: "division by zero"}
		}
		return NewIntDatum(a % b), nil
	}
	ua, ub := int64ToAbsUint64(a), int64ToAbsUint64(b)
	gcd := ua
	for r := ub; r != 0; {
		gcd, r = r, gcd%r
	}
	if name == "gcd" {
		return result(gcd)
	}
	if ua == 0 || ub == 0 {
		return NewIntDatum(0), nil
	}
	if _, err := result(gcd); err != nil {
		return NullDatum, err
	}
	lcm := new(big.Int).Mul(new(big.Int).SetUint64(ua/gcd), new(big.Int).SetUint64(ub))
	if !lcm.IsUint64() {
		return result(math.MaxUint64)
	}
	return result(lcm.Uint64())
}

func factorial(n int64) (Datum, error) {
	switch {
	case n < 0:
		return NullDatum, &ExecError{Code: "22003", Message: "factorial of a negative number is undefined"}
	case n > 32177:
		return NullDatum, errNumericOverflow
	}
	return newNumeric(new(big.Int).MulRange(1, n), 0), nil
}

// numericFunction is the functions of numeric.
func numericFunction(name string, args []Datum) (Datum, error) {
	switch name {
	case "sqrt", "exp", "ln", "log", "log10", "power", "pow":
		switch name {
		case "log10":
			name = "log"
		case "pow":
			name = "power"
		}
		return numericMathResult(name, args)
	case "mod":
		return numericMod(args[0], args[1], 0)
	case "ceil", "ceiling", "floor", "sign", "round", "trunc":
		if name == "ceiling" {
			name = "ceil"
		}
		scale := 0
		if len(args) == 2 {
			scale = int(args[1].Int)
		}
		if d, ok := roundNumeric(name, args[0], scale); ok {
			return d, nil
		}
		return NullDatum, errNotNumeric(args[0])
	}
	if name == "width_bucket" {
		return widthBucketNumeric(args)
	}
	special := numericSpecialOf(args[0])
	n, ok := numVar{}, true
	if special == numFinite {
		if n, ok = numVarOf(args[0]); !ok {
			return NullDatum, errNotNumeric(args[0])
		}
	}
	if len(args) == 1 {
		if special != numFinite {
			switch {
			case name == "scale" || name == "min_scale":
				return NullDatum, nil
			case name == "abs" && special == numNInf:
				return NewStringDatum("Infinity"), nil
			}
			return args[0], nil
		}
		switch name {
		case "abs":
			return newNumeric(new(big.Int).Abs(n.m), n.scale), nil
		case "scale":
			return NewIntDatum(int64(n.scale)), nil
		}
		for ten := big.NewInt(10); n.scale > 0; n.scale-- {
			q, r := new(big.Int).QuoRem(n.m, ten, new(big.Int))
			if r.Sign() != 0 {
				break
			}
			n.m = q
		}
		if name == "min_scale" {
			return NewIntDatum(int64(n.scale)), nil
		}
		return newNumeric(n.m, n.scale), nil
	}
	special2 := numericSpecialOf(args[1])
	m := numVar{}
	if special2 == numFinite {
		if m, ok = numVarOf(args[1]); !ok {
			return NullDatum, errNotNumeric(args[1])
		}
	}
	if name == "div" {
		return numericDivTrunc(n, special, m, special2)
	}
	// gcd and lcm
	if special != numFinite || special2 != numFinite {
		return NewStringDatum("NaN"), nil
	}
	scale := max(n.scale, m.scale)
	a := new(big.Int).Abs(new(big.Int).Mul(n.m, pow10Big(scale-n.scale)))
	b := new(big.Int).Abs(new(big.Int).Mul(m.m, pow10Big(scale-m.scale)))
	gcd := new(big.Int).GCD(nil, nil, a, b)
	if name == "gcd" {
		return newNumeric(gcd, scale), nil
	}
	if gcd.Sign() == 0 {
		return newNumeric(gcd, scale), nil
	}
	return newNumeric(a.Mul(a.Quo(a, gcd), b), scale), nil
}

func errNotNumeric(d Datum) error {
	return &ExecError{Code: "22P02", Message: "invalid input syntax for type numeric: \"" + d.Format() + "\""}
}

// numericDivTrunc is numeric_div_trunc.
func numericDivTrunc(n numVar, ns numericSpecialKind, m numVar, ms numericSpecialKind) (Datum, error) {
	divisor := 0
	switch ms {
	case numFinite:
		divisor = m.m.Sign()
	case numPInf:
		divisor = 1
	case numNInf:
		divisor = -1
	}
	switch {
	case ns == numNaN || ms == numNaN || ns != numFinite && ms != numFinite:
		return NewStringDatum("NaN"), nil
	case divisor == 0:
		return NullDatum, &ExecError{Code: "22012", Message: "division by zero"}
	case ns != numFinite:
		if (ns == numPInf) == (divisor > 0) {
			return NewStringDatum("Infinity"), nil
		}
		return NewStringDatum("-Infinity"), nil
	case ms != numFinite:
		return newNumeric(new(big.Int), 0), nil
	}
	scale := max(n.scale, m.scale)
	a := new(big.Int).Mul(n.m, pow10Big(scale-n.scale))
	b := new(big.Int).Mul(m.m, pow10Big(scale-m.scale))
	return newNumeric(a.Quo(a, b), 0), nil
}

func errWidthBucket(message string) error {
	return &ExecError{Code: "2201G", Message: message}
}

const (
	bucketCountMessage = "count must be greater than zero"
	bucketNaNMessage   = "operand, lower bound, and upper bound cannot be NaN"
	bucketBoundMessage = "lower and upper bounds must be finite"
	bucketEqualMessage = "lower bound cannot equal upper bound"
)

// bucketAbove is the bucket for what lies at or after the second bound.
func bucketAbove(count int64) (Datum, error) {
	if count == math.MaxInt32 {
		return NullDatum, &ExecError{Code: "22003", Message: "integer out of range"}
	}
	return NewIntDatum(count + 1), nil
}

// widthBucketFloat is width_bucket_float8.
func widthBucketFloat(args []Datum) (Datum, error) {
	var in [3]float64
	for i := range in {
		in[i], _ = strconv.ParseFloat(args[i].Format(), 64)
	}
	operand, low, high, count := in[0], in[1], in[2], args[3].Int
	switch {
	case count <= 0:
		return NullDatum, errWidthBucket(bucketCountMessage)
	case math.IsNaN(operand) || math.IsNaN(low) || math.IsNaN(high):
		return NullDatum, errWidthBucket(bucketNaNMessage)
	case math.IsInf(low, 0) || math.IsInf(high, 0):
		return NullDatum, errWidthBucket(bucketBoundMessage)
	case low == high:
		return NullDatum, errWidthBucket(bucketEqualMessage)
	case low > high:
		operand, low, high = -operand, -low, -high
	}
	switch {
	case operand < low:
		return NewIntDatum(0), nil
	case operand >= high:
		return bucketAbove(count)
	}
	part := (operand - low) / (high - low)
	if math.IsInf(high-low, 0) {
		part = (operand/2 - low/2) / (high/2 - low/2)
	}
	// The quotient could round to 1.
	return NewIntDatum(min(int64(float64(count)*part), count-1) + 1), nil
}

// widthBucketNumeric is width_bucket_numeric.
func widthBucketNumeric(args []Datum) (Datum, error) {
	count := args[3].Int
	if count <= 0 {
		return NullDatum, errWidthBucket(bucketCountMessage)
	}
	var in [3]numVar
	var special [3]numericSpecialKind
	scale := 0
	for i := range in {
		if special[i] = numericSpecialOf(args[i]); special[i] != numFinite {
			continue
		}
		v, ok := numVarOf(args[i])
		if !ok {
			return NullDatum, errNotNumeric(args[i])
		}
		in[i] = v
		scale = max(scale, v.scale)
	}
	switch {
	case special[0] == numNaN || special[1] == numNaN || special[2] == numNaN:
		return NullDatum, errWidthBucket(bucketNaNMessage)
	case special[1] != numFinite || special[2] != numFinite:
		return NullDatum, errWidthBucket(bucketBoundMessage)
	}
	aligned := func(i int) *big.Int { return new(big.Int).Mul(in[i].m, pow10Big(scale-in[i].scale)) }
	low, high := aligned(1), aligned(2)
	width := new(big.Int).Sub(high, low)
	if width.Sign() == 0 {
		return NullDatum, errWidthBucket(bucketEqualMessage)
	}
	if special[0] != numFinite {
		if (special[0] == numPInf) == (width.Sign() > 0) {
			return bucketAbove(count)
		}
		return NewIntDatum(0), nil
	}
	offset := aligned(0)
	offset.Sub(offset, low)
	switch {
	case offset.Sign()*width.Sign() < 0:
		return NewIntDatum(0), nil
	case offset.CmpAbs(width) >= 0:
		return bucketAbove(count)
	}
	offset.Mul(offset, big.NewInt(count))
	return NewIntDatum(offset.Quo(offset, width).Int64() + 1), nil
}

const radiansPerDegree = 0.0174532925199432957692

var errInputOutOfRange = &ExecError{Code: "22003", Message: "input is out of range"}

// floatFunction is the functions of float8 in float.c.
func floatFunction(name string, in []float64) (r float64, err error) {
	if len(in) == 0 {
		return math.Pi, nil
	}
	x := in[0]
	switch name {
	case "abs":
		return math.Abs(x), nil
	case "ceil", "ceiling":
		return math.Ceil(x), nil
	case "floor":
		return math.Floor(x), nil
	case "round":
		return math.RoundToEven(x), nil
	case "trunc":
		return math.Trunc(x), nil
	case "sign":
		switch {
		case x > 0:
			return 1, nil
		case x < 0:
			return -1, nil
		}
		return 0, nil
	case "sqrt", "exp", "ln", "log", "log10", "power", "pow":
		return floatMath(name, in)
	}
	for _, f := range in {
		if math.IsNaN(f) {
			return math.NaN(), nil
		}
	}
	infinite := math.IsInf(x, 0)
	overflows := true // an infinite result is an error
	switch name {
	case "cbrt":
		r, overflows = libm.Cbrt(x), !infinite
	case "degrees":
		r, overflows = x/radiansPerDegree, !infinite
	case "radians":
		if r = x * radiansPerDegree; r == 0 && x != 0 {
			return 0, errFloatUnderflow
		}
		overflows = !infinite
	case "sin", "cos", "tan", "cot", "sind", "cosd", "tand", "cotd":
		if infinite {
			return 0, errInputOutOfRange
		}
		switch name {
		case "sin":
			r = libm.Sin(x)
		case "cos":
			r = libm.Cos(x)
		case "tan":
			return libm.Tan(x), nil
		case "cot":
			return 1 / libm.Tan(x), nil
		default:
			return degreeFunction(name, x), nil
		}
	case "asin", "acos", "asind", "acosd":
		if x < -1 || x > 1 {
			return 0, errInputOutOfRange
		}
		switch name {
		case "asin":
			r = libm.Asin(x)
		case "acos":
			r = libm.Acos(x)
		case "asind":
			r = math.Copysign(asindQ1(math.Abs(x)), x)
			if x == 0 {
				r = asindQ1(x)
			}
		case "acosd":
			if x >= 0 {
				r = acosdQ1(x)
			} else {
				r = 90 + asindQ1(-x)
			}
		}
	case "atan":
		r = libm.Atan(x)
	case "atand":
		r = libm.Atan(x) / atan10 * 45
	case "atan2":
		r = libm.Atan2(x, in[1])
	case "atan2d":
		r = libm.Atan2(x, in[1]) / atan10 * 45
	case "sinh":
		return libm.Sinh(x), nil
	case "cosh":
		return libm.Cosh(x), nil
	case "tanh":
		r = libm.Tanh(x)
	case "asinh":
		return libm.Asinh(x), nil
	case "acosh":
		if x < 1 {
			return 0, errInputOutOfRange
		}
		return libm.Acosh(x), nil
	case "atanh":
		if x < -1 || x > 1 {
			return 0, errInputOutOfRange
		}
		return libm.Atanh(x), nil
	case "erf":
		r = math.Erf(x)
	case "erfc":
		r = math.Erfc(x)
	case "gamma":
		if infinite {
			if x < 0 {
				return 0, errFloatOverflow
			}
			return x, nil
		}
		switch r = math.Gamma(x); {
		case math.IsInf(r, 0) || math.IsNaN(r):
			return 0, errFloatOverflow
		case r == 0:
			return 0, errFloatUnderflow
		}
	case "lgamma":
		r, _ = math.Lgamma(x)
		overflows = !infinite
	}
	if overflows && math.IsInf(r, 0) {
		return 0, errFloatOverflow
	}
	return r, nil
}

// The functions of degrees give exact results where the angle has one: each
// quotient has the value at such an angle below it (init_degree_constants).
var (
	sin30         = libm.Sin(30 * float64(radiansPerDegree))
	oneMinusCos60 = 1 - libm.Cos(60*float64(radiansPerDegree))
	asin05        = libm.Asin(0.5)
	acos05        = libm.Acos(0.5)
	atan10        = libm.Atan(1)
	tan45         = sindQ1(45) / cosdQ1(45)
	cot45         = cosdQ1(45) / sindQ1(45)
)

func asindQ1(x float64) float64 {
	if x <= 0.5 {
		return libm.Asin(x) / asin05 * 30
	}
	return 90 - libm.Acos(x)/acos05*60
}

func acosdQ1(x float64) float64 {
	if x <= 0.5 {
		return 90 - libm.Asin(x)/asin05*30
	}
	return libm.Acos(x) / acos05 * 60
}

func sind0To30(x float64) float64 { return libm.Sin(x*radiansPerDegree) / sin30 / 2 }

func cosd0To60(x float64) float64 {
	return 1 - (1-libm.Cos(x*radiansPerDegree))/oneMinusCos60/2
}

func sindQ1(x float64) float64 {
	if x <= 30 {
		return sind0To30(x)
	}
	return cosd0To60(90 - x)
}

func cosdQ1(x float64) float64 {
	if x <= 60 {
		return cosd0To60(x)
	}
	return sind0To30(90 - x)
}

// degreeFunction is sind, cosd, tand and cotd: the angle is brought to the first
// quadrant.
func degreeFunction(name string, x float64) float64 {
	sign := 1.0
	x = math.Mod(x, 360)
	if x < 0 {
		x = -x
		if name != "cosd" {
			sign = -sign
		}
	}
	if x > 180 {
		x = 360 - x
		if name != "cosd" {
			sign = -sign
		}
	}
	if x > 90 {
		x = 180 - x
		if name != "sind" {
			sign = -sign
		}
	}
	var r float64
	switch name {
	case "sind":
		return sign * sindQ1(x)
	case "cosd":
		return sign * cosdQ1(x)
	case "tand":
		r = sign * (sindQ1(x) / cosdQ1(x) / tan45)
	default:
		r = sign * (cosdQ1(x) / sindQ1(x) / cot45)
	}
	if r == 0 {
		return 0 // no minus zero
	}
	return r
}
