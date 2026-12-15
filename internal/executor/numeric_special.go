package executor

import (
	"github.com/goopg/goopg/internal/parser"
)

// numericSpecialKind classifies a numeric operand for the special-value rules
// of numeric.c: 0 finite, and the three NUMERIC_SPECIAL values. A special is
// the string Datum numericSpecialDatum makes.
type numericSpecialKind int

const (
	numFinite numericSpecialKind = iota
	numNaN
	numPInf
	numNInf
)

func numericSpecialOf(d Datum) numericSpecialKind {
	if d.Kind != KindString {
		return numFinite
	}
	switch d.StringValue() {
	case "NaN":
		return numNaN
	case "Infinity":
		return numPInf
	case "-Infinity":
		return numNInf
	}
	return numFinite
}

// numericSpecialSign is numeric_sign_internal for a finite numeric or integer.
func numericSpecialSign(d Datum) int {
	promoteIntOperand(&d)
	if d.Kind != KindNumeric {
		return 0
	}
	c, err := numericCmp(d, numericFromInt(0))
	if err != nil {
		return 0
	}
	return c
}

// numericSpecialArith is the NUMERIC_IS_SPECIAL branch of numeric_add,
// numeric_sub, numeric_mul, numeric_div and numeric_mod (numeric.c): the
// result when at least one operand is NaN or ±Infinity. ok is false when
// neither is, or when the other operand is not a numeric or integer, so the
// caller's ordinary arithmetic runs. P0-E9.
func numericSpecialArith(op parser.OpCode, left, right Datum) (Datum, bool, error) {
	lk, rk := numericSpecialOf(left), numericSpecialOf(right)
	if lk == numFinite && rk == numFinite {
		return Datum{}, false, nil
	}
	isNumericOperand := func(d Datum, k numericSpecialKind) bool {
		return k != numFinite || d.Kind == KindNumeric || d.Kind == KindInt
	}
	if !isNumericOperand(left, lk) || !isNumericOperand(right, rk) {
		return Datum{}, false, nil
	}
	nan := NewStringDatum("NaN")
	inf := func(sign int) Datum {
		if sign < 0 {
			return NewStringDatum("-Infinity")
		}
		return NewStringDatum("Infinity")
	}
	// sign of an operand: ±1 for an infinity, the value's sign when finite.
	sign := func(d Datum, k numericSpecialKind) int {
		switch k {
		case numPInf:
			return 1
		case numNInf:
			return -1
		}
		return numericSpecialSign(d)
	}
	if lk == numNaN || rk == numNaN {
		return nan, true, nil
	}
	ls, rs := sign(left, lk), sign(right, rk)
	// numeric_div / numeric_mod report this with no position.
	divByZero := &ExecError{Code: "22012", Message: "division by zero"}
	switch op {
	case parser.OpAdd, parser.OpSub:
		if op == parser.OpSub {
			rs = -rs
		}
		lInf, rInf := lk != numFinite, rk != numFinite
		switch {
		case lInf && rInf:
			if ls != rs {
				return nan, true, nil // Inf + -Inf
			}
			return inf(ls), true, nil
		case lInf:
			return inf(ls), true, nil
		default:
			return inf(rs), true, nil
		}
	case parser.OpMul:
		if ls == 0 || rs == 0 {
			return nan, true, nil // Inf * 0
		}
		return inf(ls * rs), true, nil
	case parser.OpDiv:
		if lk != numFinite {
			if rk != numFinite {
				return nan, true, nil // Inf / Inf
			}
			if rs == 0 {
				return Datum{}, true, divByZero
			}
			return inf(ls * rs), true, nil
		}
		// finite / ±Inf
		return numericFromInt(0), true, nil
	case parser.OpMod:
		if lk != numFinite {
			if rk == numFinite && rs == 0 {
				return Datum{}, true, divByZero
			}
			return nan, true, nil
		}
		// finite % ±Inf is the dividend.
		promoteIntOperand(&left)
		return left, true, nil
	}
	return Datum{}, false, nil
}

// compareNumericSpecial is cmp_numerics' ordering when one operand is a
// numeric special and the other a number: NaN sorts above everything and
// equals NaN, ±Infinity sort beyond every finite value. ok is false when
// neither operand is a special or the other is not a number (two string
// specials already compare correctly as text).
func compareNumericSpecial(a, b Datum) (int, bool) {
	ak, bk := numericSpecialOf(a), numericSpecialOf(b)
	if ak == numFinite && bk == numFinite {
		return 0, false
	}
	if (ak == numFinite && a.Kind != KindNumeric && a.Kind != KindInt) ||
		(bk == numFinite && b.Kind != KindNumeric && b.Kind != KindInt) {
		return 0, false
	}
	rank := func(k numericSpecialKind) int {
		switch k {
		case numNInf:
			return -1
		case numPInf:
			return 1
		case numNaN:
			return 2
		}
		return 0
	}
	ra, rb := rank(ak), rank(bk)
	switch {
	case ra < rb:
		return -1, true
	case ra > rb:
		return 1, true
	}
	return 0, true
}
