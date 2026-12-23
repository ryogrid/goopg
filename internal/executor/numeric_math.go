package executor

import (
	"math"
	"math/big"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// numeric sqrt, exp, ln, log and power. The scale of a result is part of what
// the user sees, so its choice follows numeric.c line by line; the arithmetic
// is that of big.Int, rounded where numeric.c rounds.

const (
	numericMaxDisplay     = 1000 // NUMERIC_MAX_DISPLAY_SCALE
	numericMaxResultScale = 2000 // NUMERIC_MAX_RESULT_SCALE
	numericWeightMax      = math.MaxInt16
	numericDecDigits      = 4 // DEC_DIGITS: weights count digits of base 10000
	log10E                = 0.434294481903252
)

// numVar is m * 10^-scale. The scale is negative while ln reduces a large
// argument.
type numVar struct {
	m     *big.Int
	scale int
}

// numVarOf is the value of a finite number, also one that is held as text.
func numVarOf(d Datum) (_ numVar, ok bool) {
	switch d.Kind {
	case KindInt:
		return numInt(d.Int), true
	case KindNumeric:
		return numVar{numericMant(d), int(d.Scale)}, true
	case KindString:
		m, s, err := parseNumeric(d.StringValue())
		return numVar{m, int(s)}, err == nil
	}
	return numVar{}, false
}

func numInt(i int64) numVar { return numVar{big.NewInt(i), 0} }

// divRound is a / b, rounded half away from zero.
func divRound(a, b *big.Int) *big.Int {
	q, r := new(big.Int).QuoRem(a, b, new(big.Int))
	if r.Abs(r).Lsh(r, 1).CmpAbs(b) >= 0 {
		q.Add(q, big.NewInt(int64(a.Sign()*b.Sign())))
	}
	return q
}

// round is round_var; it also raises the scale.
func (v numVar) round(scale int) numVar {
	switch d := scale - v.scale; {
	case d > 0:
		return numVar{new(big.Int).Mul(v.m, pow10Big(d)), scale}
	case d < 0:
		return numVar{divRound(v.m, pow10Big(-d)), scale}
	}
	return v
}

func (v numVar) add(o numVar) numVar {
	s := max(v.scale, o.scale)
	return numVar{new(big.Int).Add(v.round(s).m, o.round(s).m), s}
}

func (v numVar) sub(o numVar) numVar { return v.add(numVar{new(big.Int).Neg(o.m), o.scale}) }

func (v numVar) cmp(o numVar) int { return v.sub(o).m.Sign() }

func (v numVar) mul(o numVar, scale int) numVar {
	return numVar{new(big.Int).Mul(v.m, o.m), v.scale + o.scale}.round(scale)
}

func (v numVar) div(o numVar, scale int) numVar {
	a, b := v.m, o.m
	if d := scale + o.scale - v.scale; d >= 0 {
		a = new(big.Int).Mul(a, pow10Big(d))
	} else {
		b = new(big.Int).Mul(b, pow10Big(-d))
	}
	return numVar{divRound(a, b), scale}
}

// digits returns the weight of v and its first n digits of base 10000.
func (v numVar) digits(n int) (weight int, digits []int64) {
	if v.m.Sign() == 0 {
		return 0, nil
	}
	abs := new(big.Int).Abs(v.m)
	weight = floorDiv(len(abs.String())-1-v.scale, numericDecDigits)
	// Move the n digits before the decimal point.
	shift := (n-1-weight)*numericDecDigits - v.scale
	if shift >= 0 {
		abs.Mul(abs, pow10Big(shift))
	} else {
		abs.Quo(abs, pow10Big(-shift))
	}
	digits = make([]int64, n)
	base, r := big.NewInt(10000), new(big.Int)
	for i := n - 1; i >= 0; i-- {
		abs.QuoRem(abs, base, r)
		digits[i] = r.Int64()
	}
	return weight, digits
}

func (v numVar) weight() int { w, _ := v.digits(1); return w }

func floorDiv(a, b int) int {
	q := a / b
	if a%b < 0 {
		q--
	}
	return q
}

func (v numVar) float() float64 {
	f := new(big.Float).SetPrec(80).SetInt(v.m)
	p := new(big.Float).SetPrec(80)
	if v.scale >= 0 {
		f.Quo(f, p.SetInt(pow10Big(v.scale)))
	} else {
		f.Mul(f, p.SetInt(pow10Big(-v.scale)))
	}
	r, _ := f.Float64()
	return r
}

// integer returns the value of v if it is integral.
func (v numVar) integer() (*big.Int, bool) {
	if v.scale <= 0 {
		return v.round(0).m, true
	}
	q, r := new(big.Int).QuoRem(v.m, pow10Big(v.scale), new(big.Int))
	return q, r.Sign() == 0
}

var (
	numOne           = numInt(1)
	numTwo           = numInt(2)
	numZeroPointNine = numVar{big.NewInt(9), 1}
	numOnePointOne   = numVar{big.NewInt(11), 1}

	errNumericOverflow = &ExecError{Code: "22003", Message: "value overflows numeric format"}
	errLogZero         = &ExecError{Code: "2201E", Message: "cannot take logarithm of zero"}
	errLogNegative     = &ExecError{Code: "2201E", Message: "cannot take logarithm of a negative number"}
	errSqrtNegative    = &ExecError{Code: "2201F", Message: "cannot take square root of a negative number"}
	errPowerZero       = &ExecError{Code: "2201F", Message: "zero raised to a negative power is undefined"}
	errPowerComplex    = &ExecError{Code: "2201F", Message: "a negative number raised to a non-integer power yields a complex result"}
)

// numericResultScale is the scale for a result whose first digit has the
// decimal weight dweight, not less than the scales of the arguments.
func numericResultScale(dweight int, args ...numVar) int {
	s := numericMinSigDigits - dweight
	for _, a := range args {
		s = max(s, a.scale)
	}
	return min(max(s, 0), numericMaxDisplay)
}

func sqrtNum(v numVar, scale int) (numVar, error) {
	if v.m.Sign() < 0 {
		return v, errSqrtNegative
	}
	x := v.m
	if d := 2*scale - v.scale; d >= 0 {
		x = new(big.Int).Mul(x, pow10Big(d))
	} else {
		x = new(big.Int).Quo(x, pow10Big(-d))
	}
	s := new(big.Int).Sqrt(x)
	if rest := new(big.Int).Sub(x, new(big.Int).Mul(s, s)); rest.Cmp(s) > 0 {
		s.Add(s, big.NewInt(1))
	}
	return numVar{s, scale}, nil
}

// expNum is exp_var.
func expNum(x numVar, scale int) (numVar, error) {
	val := x.float()
	if math.Abs(val) >= numericMaxResultScale*3 {
		if val > 0 {
			return x, errNumericOverflow
		}
		return numInt(0).round(scale), nil
	}
	dweight := int(val * log10E)
	ndiv2 := 0
	for math.Abs(val) > 0.01 {
		ndiv2++
		val /= 2
	}
	if ndiv2 > 0 {
		x = x.div(numInt(1<<ndiv2), x.scale+ndiv2)
	}
	sig := max(1+dweight+scale+int(float64(ndiv2)*0.301029995663981), 0) + 8
	local := sig - 1

	result := numOne.add(x)
	elem := x.mul(x, local).div(numTwo, local)
	for ni := int64(3); elem.m.Sign() != 0; ni++ {
		result = result.add(elem)
		elem = elem.mul(x, local).div(numInt(ni), local)
	}
	for ; ndiv2 > 0; ndiv2-- {
		result = result.mul(result, max(sig-result.weight()*2*numericDecDigits, 0))
	}
	return result.round(scale), nil
}

// lnDweight is estimate_ln_dweight.
func lnDweight(v numVar) int {
	if v.m.Sign() <= 0 {
		return 0
	}
	if v.cmp(numZeroPointNine) >= 0 && v.cmp(numOnePointOne) <= 0 {
		w, d := v.sub(numOne).digits(1)
		if d == nil {
			return 0
		}
		return w*numericDecDigits + int(math.Log10(float64(d[0])))
	}
	w, d := v.digits(2)
	ln := math.Log(float64(d[0]*10000+d[1])) + float64((w-1)*numericDecDigits)*2.302585092994046
	return int(math.Log10(math.Abs(ln)))
}

// lnNum is ln_var.
func lnNum(v numVar, scale int) (numVar, error) {
	switch v.m.Sign() {
	case 0:
		return v, errLogZero
	case -1:
		return v, errLogNegative
	}
	x, fact, nsqrt := v, numTwo, 0
	for x.cmp(numZeroPointNine) <= 0 || x.cmp(numOnePointOne) >= 0 {
		var err error
		if x, err = sqrtNum(x, scale-x.weight()*numericDecDigits/2+8); err != nil {
			return x, err
		}
		fact = fact.mul(numTwo, 0)
		nsqrt++
	}
	local := scale + int(float64(nsqrt+1)*0.301029995663981) + 8

	result := x.sub(numOne).div(x.add(numOne), local)
	xx := result
	x = result.mul(result, local)
	for ni := int64(3); ; ni += 2 {
		xx = xx.mul(x, local)
		elem := xx.div(numInt(ni), local)
		if elem.m.Sign() == 0 {
			break
		}
		result = result.add(elem)
	}
	return result.mul(fact, scale), nil
}

// logNum is log_var.
func logNum(base, num numVar) (numVar, error) {
	baseWeight, numWeight := lnDweight(base), lnDweight(num)
	weight := numWeight - baseWeight
	scale := numericResultScale(weight, base, num)
	lnBase, err := lnNum(base, max(scale+weight-baseWeight+8, 0))
	if err != nil {
		return base, err
	}
	n, err := lnNum(num, max(scale+weight-numWeight+8, 0))
	if err != nil {
		return base, err
	}
	if lnBase.m.Sign() == 0 {
		return base, &ExecError{Code: "22012", Message: "division by zero"}
	}
	return n.div(lnBase, scale), nil
}

// powerNum is power_var.
func powerNum(base, exp numVar) (numVar, error) {
	n, integral := exp.integer()
	if integral && n.IsInt64() && n.Int64() >= math.MinInt32 && n.Int64() <= math.MaxInt32 {
		return powerIntNum(base, int(n.Int64()), exp.scale)
	}
	if base.m.Sign() == 0 {
		return numInt(0).round(numericMinSigDigits), nil
	}
	negative := false
	if base.m.Sign() < 0 {
		if !integral {
			return base, errPowerComplex
		}
		negative = n.Bit(0) == 1
		base = numVar{new(big.Int).Abs(base.m), base.scale}
	}
	lnWeight := lnDweight(base)

	// A first calculation tells the weight of the result.
	local := max(8-lnWeight, 0)
	ln, err := lnNum(base, local)
	if err != nil {
		return base, err
	}
	val := ln.mul(exp, local).float()
	if math.Abs(val) > numericMaxResultScale*3.01 {
		if val > 0 {
			return base, errNumericOverflow
		}
		return numInt(0).round(numericMaxDisplay), nil
	}
	val *= log10E
	scale := numericResultScale(int(val), base, exp)
	local = max(max(scale+int(val), 0)-lnWeight+8, 0)
	if ln, err = lnNum(base, local); err != nil {
		return base, err
	}
	result, err := expNum(ln.mul(exp, local), scale)
	if err == nil && negative {
		result.m = new(big.Int).Neg(result.m)
	}
	return result, err
}

// powerIntNum is power_var_int.
func powerIntNum(base numVar, exp, expScale int) (numVar, error) {
	f := 0.0
	if base.m.Sign() != 0 {
		w, d := base.digits(4)
		for _, x := range d {
			f = f*10000 + float64(x)
		}
		f = float64(exp) * (math.Log10(f) + float64((w-3)*numericDecDigits))
	}
	if f > (numericWeightMax+1)*numericDecDigits {
		return base, errNumericOverflow
	}
	if f+1 < -numericMaxDisplay {
		return numInt(0).round(numericMaxDisplay), nil
	}
	scale := max(numericResultScale(int(f), base), min(expScale, numericMaxDisplay))
	switch exp {
	case 0:
		return numOne.round(scale), nil
	case 1:
		return base.round(scale), nil
	case 2:
		return base.mul(base, scale), nil
	}
	if base.m.Sign() == 0 {
		if exp < 0 {
			return base, &ExecError{Code: "22012", Message: "division by zero"}
		}
		return numInt(0).round(scale), nil
	}
	if exp == -1 {
		return numOne.div(base, scale), nil
	}

	mask := uint64(exp)
	if exp < 0 {
		mask = uint64(-exp)
	}
	sig := 1 + scale + int(f) + int(math.Log(float64(mask))) + 8
	prod, result := base, numOne
	if mask&1 != 0 {
		result = base
	}
	for mask >>= 1; mask > 0; mask >>= 1 {
		prod = prod.mul(prod, max(min(sig-2*prod.weight()*numericDecDigits, 2*prod.scale), 0))
		if mask&1 != 0 {
			result = prod.mul(result, max(min(sig-(prod.weight()+result.weight())*numericDecDigits, prod.scale+result.scale), 0))
		}
		if prod.weight() > numericWeightMax || result.weight() > numericWeightMax {
			if exp > 0 {
				return base, errNumericOverflow
			}
			return numInt(0).round(scale), nil
		}
	}
	if exp < 0 {
		return numOne.div(result, scale), nil
	}
	return result.round(scale), nil
}

// evalNumericMath is numeric_sqrt, _exp, _ln, _log and _power for arguments
// that are not NULL. ok is false if one of them is not a numeric value.
func evalNumericMath(name string, args []Datum) (_ Datum, ok bool, err error) {
	in := make([]numVar, len(args))
	special := make([]numericSpecialKind, len(args))
	infinite := false
	for i, d := range args {
		if special[i] = numericSpecialOf(d); special[i] != numFinite {
			infinite = true
		} else if in[i], ok = numVarOf(d); !ok {
			return NullDatum, false, nil
		}
	}
	if infinite {
		d, err := numericMathSpecial(name, args, in, special)
		return d, true, err
	}
	var r numVar
	switch name {
	case "sqrt":
		r, err = sqrtNum(in[0], numericResultScale(in[0].weight()*numericDecDigits/2+1, in[0]))
	case "exp":
		val := min(max(in[0].float()*log10E, -numericMaxResultScale), numericMaxResultScale)
		r, err = expNum(in[0], numericResultScale(int(val), in[0]))
	case "ln":
		r, err = lnNum(in[0], numericResultScale(lnDweight(in[0]), in[0]))
	case "log":
		if len(in) == 1 {
			in = []numVar{numInt(10), in[0]}
		}
		r, err = logNum(in[0], in[1])
	default:
		if in[0].m.Sign() == 0 && in[1].m.Sign() < 0 {
			return NullDatum, true, errPowerZero
		}
		r, err = powerNum(in[0], in[1])
	}
	if err != nil {
		return NullDatum, true, err
	}
	if r.weight() > numericWeightMax {
		return NullDatum, true, errNumericOverflow
	}
	return newNumeric(r.m, r.scale), true, nil
}

// numericMathSpecial has the rules for NaN and the infinities.
func numericMathSpecial(name string, args []Datum, in []numVar, special []numericSpecialKind) (Datum, error) {
	sign := func(i int) int {
		switch special[i] {
		case numPInf:
			return 1
		case numNInf:
			return -1
		}
		return in[i].m.Sign()
	}
	equals := func(i int, n int64) bool { return special[i] == numFinite && in[i].cmp(numInt(n)) == 0 }
	number := func(n int64) (Datum, error) { return newNumeric(big.NewInt(n), 0), nil }
	nan, inf := NewStringDatum("NaN"), NewStringDatum("Infinity")
	switch name {
	case "sqrt", "exp", "ln":
		if special[0] == numNInf {
			switch name {
			case "sqrt":
				return NullDatum, errSqrtNegative
			case "ln":
				return NullDatum, errLogNegative
			}
			return number(0)
		}
		return args[0], nil
	case "log":
		if len(in) == 1 {
			in, special = []numVar{numInt(10), in[0]}, []numericSpecialKind{numFinite, special[0]}
		}
		switch {
		case special[0] == numNaN || special[1] == numNaN:
			return nan, nil
		case sign(0) < 0 || sign(1) < 0:
			return NullDatum, errLogNegative
		case sign(0) == 0 || sign(1) == 0:
			return NullDatum, errLogZero
		case special[0] == numPInf && special[1] == numPInf:
			return nan, nil
		case special[0] == numPInf:
			return number(0)
		}
		return inf, nil
	}
	if special[0] == numNaN || special[1] == numNaN {
		if equals(1, 0) || equals(0, 1) {
			return number(1)
		}
		return nan, nil
	}
	if sign(0) == 0 && sign(1) < 0 {
		return NullDatum, errPowerZero
	}
	odd := false
	if special[1] == numFinite {
		n, integral := in[1].integer()
		if sign(0) < 0 && !integral {
			return NullDatum, errPowerComplex
		}
		odd = integral && n.Bit(0) == 1
	}
	switch {
	case equals(0, 1) || sign(1) == 0:
		return number(1)
	case sign(0) == 0:
		return number(0)
	case special[1] != numFinite:
		if equals(0, -1) {
			return number(1)
		}
		large := special[0] != numFinite || (numVar{new(big.Int).Abs(in[0].m), in[0].scale}).cmp(numOne) > 0
		if large == (sign(1) > 0) {
			return inf, nil
		}
		return number(0)
	case sign(1) < 0:
		return number(0)
	case special[0] == numNInf && odd:
		return NewStringDatum("-Infinity"), nil
	}
	return inf, nil
}

// evalMathFunc is sqrt, exp, ln, log or power, of numeric or float8 as the
// planner chose.
func evalMathFunc(name string, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if !optimizer.NumericMath(name, x.Args) {
		return evalFloatMath(name, x, slot, ctx)
	}
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		var err error
		if args[i], err = evalExprSlot(a, slot, ctx); err != nil {
			return NullDatum, err
		}
	}
	return numericMathResult(name, args)
}

// isNumericPower tells whether x is ^ of numeric.
func isNumericPower(x *optimizer.BinaryOp) bool {
	return x.Op == parser.OpPow && optimizer.NumericMath("power", []optimizer.Expr{x.Left, x.Right})
}

func numericMathResult(name string, args []Datum) (Datum, error) {
	for _, a := range args {
		if a.IsNull() {
			return NullDatum, nil
		}
	}
	d, ok, err := evalNumericMath(name, args)
	if !ok && err == nil {
		err = &ExecError{Code: "22P02", Message: "invalid input syntax for type numeric"}
	}
	return d, err
}
