package executor

import (
	"math"
	"math/big"
	"strconv"

	"github.com/goopg/goopg/internal/optimizer"
)

// evalRounding is ceil, floor, round, trunc and sign of a value that is not
// NULL; scale is the second argument of round and trunc. ok is false for a
// value that is not a number.
func evalRounding(name string, arg optimizer.Expr, v Datum, scale int) (_ Datum, ok bool) {
	if v.Kind == KindInt && (scale >= 0 || name != "round" && name != "trunc") {
		if name == "sign" {
			v.Int = int64(cmpInt64(v.Int, 0))
		}
		return v, true
	}
	if isFloatResultType(optimizer.ExprType(arg).Name) {
		f, err := strconv.ParseFloat(v.Format(), 64)
		if err != nil {
			return NullDatum, false
		}
		switch name {
		case "ceil":
			f = math.Ceil(f)
		case "floor":
			f = math.Floor(f)
		case "round":
			f = math.RoundToEven(f)
		case "trunc":
			f = math.Trunc(f)
		default:
			switch {
			case f > 0:
				f = 1
			case f < 0:
				f = -1
			default:
				f = 0
			}
		}
		return floatTextDatum(PGFloatOut(f, 64)), true
	}
	return roundNumeric(name, v, scale)
}

// roundNumeric is numeric_ceil, _floor, _round, _trunc and _sign.
func roundNumeric(name string, v Datum, scale int) (_ Datum, ok bool) {
	switch special := numericSpecialOf(v); {
	case special == numFinite:
	case name == "sign" && special == numPInf:
		return NewNumericInt64Datum(1, 0), true
	case name == "sign" && special == numNInf:
		return NewNumericInt64Datum(-1, 0), true
	default:
		return v, true
	}
	n, ok := numVarOf(v)
	if !ok {
		return NullDatum, false
	}
	scale = min(max(scale, -numericMaxResultScale), numericMaxResultScale)
	switch name {
	case "sign":
		return NewNumericInt64Datum(int64(n.m.Sign()), 0), true
	case "round":
		return roundNumericExact(v, scale), true
	case "trunc":
		if scale < n.scale {
			n = numVar{new(big.Int).Quo(n.m, pow10Big(n.scale-scale)), scale}
		}
		n = n.round(max(scale, 0))
	default:
		q, integral := n.integer()
		if !integral && (n.m.Sign() > 0) == (name == "ceil") {
			q = new(big.Int).Add(q, big.NewInt(int64(n.m.Sign())))
		}
		n = numVar{q, 0}
	}
	return newNumeric(n.m, n.scale), true
}

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
