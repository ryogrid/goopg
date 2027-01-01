package executor

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

var (
	bigNumericTen      = big.NewInt(10)
	bigNumericMinInt64 = big.NewInt(-9223372036854775808)
	bigNumericMaxInt64 = big.NewInt(9223372036854775807)
)

// int64Pow10[i] = 10^i for i in [0, 18]. 10^19 overflows
// int64. Used by mulInt64Pow10 for scale alignment in the
// M0074-0006 int64 fast-path.
var int64Pow10 = [19]int64{
	1, 10, 100, 1000, 10000, 100000, 1000000,
	10000000, 100000000, 1000000000,
	10000000000, 100000000000, 1000000000000,
	10000000000000, 100000000000000,
	1000000000000000, 10000000000000000,
	100000000000000000, 1000000000000000000,
}

// mulInt64Pow10 returns v * 10^exp, with ok=false on
// int64 overflow. exp must be ≥ 0. The bound check uses
// division (math.MaxInt64 / p) to avoid the multiply
// itself wrapping. (M0074-0006.)
func mulInt64Pow10(v int64, exp int) (int64, bool) {
	if exp < 0 {
		// Negative exponent is a caller bug.
		return 0, false
	}
	if v == 0 {
		// Zero never overflows, regardless of exp.
		return 0, true
	}
	if exp > 18 {
		// 10^exp > MaxInt64; non-zero v always overflows.
		return 0, false
	}
	if exp == 0 {
		return v, true
	}
	p := int64Pow10[exp]
	if v > 0 {
		if v > math.MaxInt64/p {
			return 0, false
		}
	} else {
		if v < math.MinInt64/p {
			return 0, false
		}
	}
	return v * p, true
}

// alignNumericInt64 brings two int64 mantissas to a
// common scale via mulInt64Pow10. ok=false on overflow.
// (M0074-0006.)
func alignNumericInt64(am int64, ascale int16, bm int64, bscale int16) (int64, int64, bool) {
	diff := int(ascale) - int(bscale)
	switch {
	case diff == 0:
		return am, bm, true
	case diff > 0:
		// a has more decimals; scale b up by 10^diff
		scaled, ok := mulInt64Pow10(bm, diff)
		if !ok {
			return 0, 0, false
		}
		return am, scaled, true
	default:
		scaled, ok := mulInt64Pow10(am, -diff)
		if !ok {
			return 0, 0, false
		}
		return scaled, bm, true
	}
}

// numericCmpInt64Fast compares two int64-mantissa NUMERIC
// values after scale alignment. Returns (cmp, ok) where
// ok=false signals overflow during alignment — caller
// should fall through to the big.Int slow path.
// (M0074-0006.)
func numericCmpInt64Fast(am int64, ascale int16, bm int64, bscale int16) (int, bool) {
	am2, bm2, ok := alignNumericInt64(am, ascale, bm, bscale)
	if !ok {
		return 0, false
	}
	switch {
	case am2 < bm2:
		return -1, true
	case am2 > bm2:
		return 1, true
	}
	return 0, true
}

// addInt64Overflow returns a + b, with ok=false on int64
// overflow. (M0074-0006.)
func addInt64Overflow(a, b int64) (int64, bool) {
	r := a + b
	// Overflow iff sign(a) == sign(b) && sign(r) != sign(a).
	if (a >= 0) == (b >= 0) && (r >= 0) != (a >= 0) {
		return 0, false
	}
	return r, true
}

// subInt64Overflow returns a - b, with ok=false on int64
// overflow. (M0074-0006.)
func subInt64Overflow(a, b int64) (int64, bool) {
	r := a - b
	// Overflow iff sign(a) != sign(b) && sign(r) != sign(a).
	if (a >= 0) != (b >= 0) && (r >= 0) != (a >= 0) {
		return 0, false
	}
	return r, true
}

// mulInt64Overflow returns a * b, with ok=false on int64
// overflow. (M0074-0006.)
func mulInt64Overflow(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	// MinInt64 * -1 overflows.
	if a == math.MinInt64 || b == math.MinInt64 {
		if a == -1 || b == -1 {
			return 0, false
		}
	}
	r := a * b
	if r/b != a {
		return 0, false
	}
	return r, true
}

// numericMinSigDigits mirrors upstream's NUMERIC_MIN_SIG_DIGITS
// (postgres/src/include/utils/numeric.h:50). Division ensures the
// result carries at least this many significant decimal digits,
// which is enough for float8-equivalent precision and matches
// upstream's TPC-H output byte-for-byte.
const numericMinSigDigits = 16

// numericMaxDisplayScale mirrors upstream's NUMERIC_DSCALE_MASK =
// 0x3FFF = 16383 (postgres/src/backend/utils/adt/numeric.c:236-237)
// — the 14-bit dscale field width, i.e. the internal-arithmetic
// ceiling on intermediate results' fractional-digit count.
//
// This is distinct from NUMERIC_MAX_PRECISION = 1000
// (postgres/src/include/utils/numeric.h), which caps only
// typmod-coercion (NUMERIC(P,S) column/cast precision) and is
// enforced separately in roundNumericToScale (expr.go) — do not
// conflate the two. (M0134-0050.)
const numericMaxDisplayScale = 16383

// numericMant returns d's mantissa as a *big.Int, regardless of
// whether d is in the int64 fast-path lane (NumericBig == nil) or
// the big-int overflow lane (NumericBig != nil). Always returns a
// fresh *big.Int so callers can mutate without aliasing the Datum.
func numericMant(d Datum) *big.Int {
	if isBigNumeric(d) {
		// NumericBigValue decodes into a fresh big.Int already; copying it
		// again was a second allocation per big operand (M0122-0012 slice 68).
		return d.NumericBigValue()
	}
	return big.NewInt(d.NumericMantissaValue())
}

// newNumeric constructs a KindNumeric Datum from a *big.Int
// mantissa and an int (scale). When the mantissa fits in int64 the
// result lands on the fast path (NumericMantissa); otherwise it
// stays in the *big.Int lane (NumericBig). Scale ≤ 0 is rejected
// only for negative values (the caller should already have clamped
// to the upstream-compatible 0..16383 range); we tolerate scale=0
// because that's the common case for integer-shaped NUMERICs.
func newNumeric(b *big.Int, scale int) Datum {
	if scale > numericMaxDisplayScale {
		// Defensive: callers should have clamped already, but
		// arithmetic at the int16 boundary is still well-defined
		// — just clip rather than corrupt.
		scale = numericMaxDisplayScale
	}
	if scale < 0 {
		scale = 0
	}
	if b.Cmp(bigNumericMinInt64) >= 0 && b.Cmp(bigNumericMaxInt64) <= 0 {
		return Datum{Kind: KindNumeric, Int: b.Int64(), Scale: int16(scale)}
	}
	// NewNumericBigDatum copies b's bytes and keeps no reference to b, so b
	// is passed as is (M0122-0012 slice 68).
	return NewNumericBigDatum(b, int16(scale))
}

// parseNumericFast attempts an int64-only fast path for the
// overwhelmingly common case where the textual NUMERIC literal is a
// plain decimal integer with no fraction, no exponent, and a value
// fitting in 18 decimal digits (always int64-safe). Returns
// (mantissa, scale=0, true) on success; (0, 0, false) when the input
// requires the *big.Int slow path. (M0058-0003.)
//
// HammerDB's TPC-H schema declares all integer columns as NUMERIC,
// parseNumericFastScale parses a NUMERIC text value with support for
// decimal points. On success, returns the mantissa as int64 and the
// actual scale (number of fractional digits).
//
// The mantissa represents the value × 10^scale. For example:
//
//	"123.45" → (12345, 2, true)     — 12345 × 10⁻² = 123.45
//	"-0.01"  → (-1, 2, true)        — -1 × 10⁻² = -0.01
//	"42"     → (42, 0, true)        — 42 × 10⁰ = 42
//
// Falls back to (0, 0, false) when:
//   - The value exceeds 18 decimal digits (int64 overflow risk)
//   - An exponent notation (e/E) is present
//   - Any character other than [+-]?[0-9]*[.]?[0-9]* digit is present
//
// expectedScale, when >= 0, is the column's declared scale (e.g. 2 for
// NUMERIC(15,2)). When expectedScale >= 0 and the actual scale differs, the
// function returns false — the caller should fall back to the big.Int path.
//
// See docs/design/tpch-round5-fixes/06.
func parseNumericFastScale(text string, expectedScale int16) (int64, int16, bool) {
	if len(text) == 0 {
		return 0, 0, false
	}
	// Strip leading sign.
	neg := false
	s := text
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg = true
		s = s[1:]
	}
	if len(s) == 0 {
		return 0, 0, false
	}
	// The digits, without the point, as an int64. Leading zeros carry no
	// magnitude, so they must not count against the 18-digit int64 budget.
	// Without this, `0.060000000000000005` — which PostgreSQL produces by
	// constant-folding `0.05 + 0.01`, and which TPC-H Q6 therefore evaluates once
	// per scanned row — spells 19 digit characters, fails the cap, and falls into
	// math/big for a mantissa (60000000000000005) that fits int64 with three
	// orders of magnitude to spare.
	var v int64
	seen, digits, dot := false, 0, -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' && dot < 0 {
			dot = i
			continue
		}
		if c < '0' || c > '9' { // an exponent, or no number
			return 0, 0, false
		}
		seen = true
		if v = v*10 + int64(c-'0'); v != 0 {
			if digits++; digits > 18 {
				return 0, 0, false
			}
		}
	}
	if !seen {
		return 0, 0, false
	}
	if neg {
		v = -v
	}
	actualScale := int16(0)
	if dot >= 0 {
		if len(s)-dot-1 > numericMaxDisplayScale {
			return 0, 0, false
		}
		actualScale = int16(len(s) - dot - 1)
	}
	// When the column has a declared scale, verify it matches.
	if expectedScale >= 0 && actualScale != expectedScale {
		return 0, 0, false
	}
	return v, actualScale, true
}

// parseNumericFastInt parses a NUMERIC text value that is an integer
// (no decimal point, no fractional part). Returns (value, scale=0, true)
// on success.  This is the renamed original parseNumericFast.
func parseNumericFastInt(text string) (int64, int16, bool) {
	s := text
	if len(s) == 0 {
		return 0, 0, false
	}
	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg = true
		s = s[1:]
	}
	if len(s) == 0 || len(s) > 18 {
		return 0, 0, false
	}
	var v int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, 0, false
		}
		v = v*10 + int64(c-'0')
	}
	if neg {
		v = -v
	}
	return v, 0, true
}

// parseNumericFast is the legacy wrapper; prefers the integer-only fast path.
// New callers should use parseNumericFastInt or parseNumericFastScale directly.
func parseNumericFast(text string) (int64, int16, bool) {
	return parseNumericFastInt(text)
}

// parseNumeric parses a SQL NUMERIC literal — `123`, `123.45`,
// `-1.5`, `1.5e3`, `1.5e-2` — into a (mantissa *big.Int, scale)
// pair. Scale is non-negative; positive exponents shift digits out
// of the fractional part (raising or lowering scale), negative
// exponents shift them in. Returns an error for malformed input.
//
// Unlike the original int64-bounded parser, this one accepts
// arbitrary precision — the carrier is *big.Int. The returned
// mantissa fits in int64 for the common case (callers go via
// newNumeric to land on the fast path).
//
// Hot callers should try parseNumericFast first (M0058-0003).
func parseNumeric(text string) (*big.Int, int16, error) {
	s := strings.TrimSpace(text)
	if s == "" {
		return nil, 0, fmt.Errorf("empty numeric literal")
	}
	neg := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		s = s[1:]
	}
	if len(s) > 2 && s[0] == '0' {
		switch s[1] | 0x20 {
		case 'b':
			return parseNondecimalNumeric(text, s[2:], 2, neg)
		case 'o':
			return parseNondecimalNumeric(text, s[2:], 8, neg)
		case 'x':
			return parseNondecimalNumeric(text, s[2:], 16, neg)
		}
	}
	if strings.Contains(s, "_") {
		// Between two digits (set_var_from_str).
		for i := range s {
			if s[i] == '_' && (i == 0 || i+1 == len(s) || !isDigit(s[i-1]) || !isDigit(s[i+1])) {
				return nil, 0, fmt.Errorf("invalid numeric literal %q", text)
			}
		}
		s = strings.ReplaceAll(s, "_", "")
	}
	mantissaStr := s
	exp := 0
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissaStr = s[:i]
		expStr := s[i+1:]
		v, err := strconv.Atoi(expStr)
		if err != nil {
			return nil, 0, fmt.Errorf("invalid numeric exponent %q", expStr)
		}
		exp = v
	}
	intPart, fracPart := mantissaStr, ""
	if i := strings.IndexByte(mantissaStr, '.'); i >= 0 {
		intPart = mantissaStr[:i]
		fracPart = mantissaStr[i+1:]
	}
	if intPart == "" && fracPart == "" {
		return nil, 0, fmt.Errorf("invalid numeric literal %q", text)
	}
	digits := intPart + fracPart
	if digits == "" {
		return nil, 0, fmt.Errorf("invalid numeric literal %q", text)
	}
	mantissa := new(big.Int)
	if _, ok := mantissa.SetString(digits, 10); !ok {
		return nil, 0, fmt.Errorf("invalid numeric literal %q", text)
	}
	if neg {
		mantissa.Neg(mantissa)
	}
	scale := len(fracPart) - exp
	if scale < 0 {
		shift := new(big.Int).Exp(bigNumericTen, big.NewInt(int64(-scale)), nil)
		mantissa.Mul(mantissa, shift)
		scale = 0
	}
	if scale > numericMaxDisplayScale {
		return nil, 0, fmt.Errorf("numeric scale %d exceeds %d", scale, numericMaxDisplayScale)
	}
	return mantissa, int16(scale), nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// parseNondecimalNumeric is set_var_from_non_decimal_integer_str; an
// underscore comes before a digit.
func parseNondecimalNumeric(text, digits string, base int, neg bool) (*big.Int, int16, error) {
	v, ok := new(big.Int).SetString(strings.ReplaceAll(digits, "_", ""), base)
	if !ok || digits[0] == '+' || digits[0] == '-' || strings.HasSuffix(digits, "_") || strings.Contains(digits, "__") {
		return nil, 0, fmt.Errorf("invalid numeric literal %q", text)
	}
	if neg {
		v.Neg(v)
	}
	return v, 0, nil
}

func init() {
	optimizer.NumericArith = foldNumericArith
}

// foldNumericArith is the planner's numeric constant folding
// (optimizer.NumericArith): the same numeric_add / numeric_sub /
// numeric_mul / numeric_div the executor runs per row, so a folded
// `0.1 + 0.2` or `1.0 / 3` carries exactly the value and display scale a
// runtime evaluation would (eval_const_expressions calls the same
// functions in PG). M0146-0041.
func foldNumericArith(op parser.OpCode, l, r string) (string, error) {
	parse := func(s string) (Datum, error) {
		m, scale, err := parseNumeric(s)
		if err != nil {
			return Datum{}, err
		}
		return newNumeric(m, int(scale)), nil
	}
	a, err := parse(l)
	if err != nil {
		return "", err
	}
	b, err := parse(r)
	if err != nil {
		return "", err
	}
	var d Datum
	switch op {
	case parser.OpAdd:
		d, err = numericAdd(a, b)
	case parser.OpSub:
		d, err = numericSub(a, b)
	case parser.OpMul:
		d, err = numericMul(a, b)
	case parser.OpDiv:
		d, err = numericDiv(a, b, 0)
		if ee, ok := err.(*ExecError); ok && ee.Code == "22012" {
			return "", fmt.Errorf("division by zero")
		}
	case parser.OpMod:
		d, err = numericMod(a, b, 0)
		if ee, ok := err.(*ExecError); ok && ee.Code == "22012" {
			return "", fmt.Errorf("division by zero")
		}
	default:
		return "", fmt.Errorf("unsupported numeric op %s", op)
	}
	if err != nil {
		return "", err
	}
	return numericText(d), nil
}

// numericFromInt promotes an int64 to KindNumeric form (scale=0).
func numericFromInt(n int64) Datum {
	return Datum{Kind: KindNumeric, Int: n, Scale: 0}
}

// promoteToNumeric brings two operands to KindNumeric so the
// arithmetic helpers can run uniformly. KindInt promotes to
// scale=0; KindString rejects with 42883 (the analyzer should
// have caught it, but evaluator-side checks keep mistakes
// localised). Both operands are returned as KindNumeric on success.
func promoteToNumeric(a, b Datum, op parser.OpCode, pos int) (Datum, Datum, error) {
	an, err := toNumeric(a, op, pos)
	if err != nil {
		return Datum{}, Datum{}, err
	}
	bn, err := toNumeric(b, op, pos)
	if err != nil {
		return Datum{}, Datum{}, err
	}
	return an, bn, nil
}

// promoteNumericOperands is promoteToNumeric for evalBinary's numeric arms
// (M0122-0012). An operand that is already numeric is passed through as is,
// and only the other one goes through toNumeric, which returns a numeric
// unchanged anyway. The result is identical; the difference is that the
// common numeric-numeric case no longer returns two 48-byte Datums through
// toNumeric's stack slots on every row (6 % of TPC-H Q1).
func promoteNumericOperands(a, b Datum, op parser.OpCode, pos int) (Datum, Datum, error) {
	var err error
	if a.Kind != KindNumeric {
		if a, err = toNumeric(a, op, pos); err != nil {
			return Datum{}, Datum{}, err
		}
	}
	if b.Kind != KindNumeric {
		if b, err = toNumeric(b, op, pos); err != nil {
			return Datum{}, Datum{}, err
		}
	}
	return a, b, nil
}

// promoteIntOperand rewrites a KindInt operand as the scale-0 numeric that
// toNumeric returns for it, in place (M0122-0012 slice 15). evalBinary's
// numeric arms call it on both operands and reach promoteNumericOperands only
// when one is still not numeric (a string, or a kind that raises 42883). The
// common case, numeric with numeric or with an int literal, then stays inline,
// and no Datum pair is returned through the stack. On TPC-H Q1, every row
// computes 1 - l_discount and 1 + l_tax: PG coerces the literal at parse time,
// while goopg promotes it per row.
func promoteIntOperand(d *Datum) {
	if d.Kind == KindInt {
		*d = numericFromInt(d.Int)
	}
}

func toNumeric(d Datum, op parser.OpCode, pos int) (Datum, error) {
	switch d.Kind {
	case KindNumeric:
		return d, nil
	case KindInt:
		return numericFromInt(d.Int), nil
	case KindString:
		if m, s, err := parseNumeric(d.StringValue()); err == nil {
			return newNumeric(m, int(s)), nil
		}
	}
	return Datum{}, &ExecError{Code: "42883", Pos: pos, Message: fmt.Sprintf("operator %s requires numeric operands", op)}
}

// alignNumericBig upscales whichever of the two operands has the
// smaller scale so both reach a common scale. Returns the aligned
// mantissas (as fresh *big.Int) and the common scale.
func alignNumericBig(am *big.Int, as int16, bm *big.Int, bs int16) (*big.Int, *big.Int, int16) {
	common := as
	if bs > common {
		common = bs
	}
	if as < common {
		shift := new(big.Int).Exp(bigNumericTen, big.NewInt(int64(common-as)), nil)
		am = new(big.Int).Mul(am, shift)
	}
	if bs < common {
		shift := new(big.Int).Exp(bigNumericTen, big.NewInt(int64(common-bs)), nil)
		bm = new(big.Int).Mul(bm, shift)
	}
	return am, bm, common
}

// numericAdd / numericSub / numericMul / numericDiv implement the
// four arithmetic operators on KindNumeric values. NULL handling
// is the caller's responsibility (evalBinary short-circuits before
// reaching these). All operate on *big.Int internally, so int64
// overflow is no longer a concern; the result lands on the int64
// fast path automatically when it fits via newNumeric.
func numericAdd(a, b Datum) (Datum, error) {
	// M0074-0006: int64 fast-path. Skip big.Int when both
	// operands are in the int64 lane and the aligned sum
	// doesn't overflow.
	if !isBigNumeric(a) && !isBigNumeric(b) {
		am, bm, ok := alignNumericInt64(a.NumericMantissaValue(), a.Scale,
			b.NumericMantissaValue(), b.Scale)
		if ok {
			scale := a.Scale
			if b.Scale > scale {
				scale = b.Scale
			}
			if r, ok := addInt64Overflow(am, bm); ok {
				return Datum{Kind: KindNumeric, Int: r, Scale: scale}, nil
			}
		}
	}
	if d, ok := numericAddUint128(a, b, false); ok {
		return d, nil
	}
	am, bm, scale := alignNumericBig(numericMant(a), a.Scale, numericMant(b), b.Scale)
	return newNumeric(new(big.Int).Add(am, bm), int(scale)), nil
}

func numericSub(a, b Datum) (Datum, error) {
	// M0074-0006: int64 fast-path. Skip big.Int when both
	// operands are in the int64 lane and the aligned diff
	// doesn't overflow.
	if !isBigNumeric(a) && !isBigNumeric(b) {
		am, bm, ok := alignNumericInt64(a.NumericMantissaValue(), a.Scale,
			b.NumericMantissaValue(), b.Scale)
		if ok {
			scale := a.Scale
			if b.Scale > scale {
				scale = b.Scale
			}
			if r, ok := subInt64Overflow(am, bm); ok {
				return Datum{Kind: KindNumeric, Int: r, Scale: scale}, nil
			}
		}
	}
	if d, ok := numericAddUint128(a, b, true); ok {
		return d, nil
	}
	am, bm, scale := alignNumericBig(numericMant(a), a.Scale, numericMant(b), b.Scale)
	return newNumeric(new(big.Int).Sub(am, bm), int(scale)), nil
}

func numericMul(a, b Datum) (Datum, error) {
	scale := int(a.Scale) + int(b.Scale)
	if scale > numericMaxDisplayScale {
		return Datum{}, fmt.Errorf("numeric scale %d exceeds %d in multiply", scale, numericMaxDisplayScale)
	}
	// M0074-0006: int64 fast-path. Skip big.Int when both
	// operands are in the int64 lane and the product
	// doesn't overflow.
	if !isBigNumeric(a) && !isBigNumeric(b) {
		if r, ok := mulInt64Overflow(a.NumericMantissaValue(), b.NumericMantissaValue()); ok {
			return Datum{Kind: KindNumeric, Int: r, Scale: int16(scale)}, nil
		}
	}
	prod := new(big.Int).Mul(numericMant(a), numericMant(b))
	return newNumeric(prod, scale), nil
}

// decimalDigitCount returns the number of decimal digits
// in |v| (returns 1 for v == 0). Uses bits.Len64 + log10
// table approximation to avoid floating-point math.
// (M0075-0005.)
//
// Algorithm: bits.Len64(v) = floor(log2(v)) + 1, so
// floor(log2(v)) = bitsLen - 1. Then floor(log10(v)) ≈
// floor(log2(v)) * log10(2). log10(2) ≈ 0.30103, scaled
// integer 1233 / 4096 = 0.30103515. The result n is an
// approximation of floor(log10(v)); refine via direct
// pow-table comparison.
func decimalDigitCount(v int64) int {
	if v == 0 {
		return 1
	}
	if v < 0 {
		v = -v
	}
	bitsLen := bits.Len64(uint64(v))
	// Approximate floor(log10(v)) — guaranteed an UPPER
	// bound, then walk down if v < 10^n.
	n := ((bitsLen - 1) * 1233) >> 12
	// Refine boundaries: if v >= 10^(n+1), bump up.
	if n+1 <= 18 && v >= int64Pow10[n+1] {
		n++
	}
	return n + 1
}

// floorDiv4 returns floor(x / 4). Go's integer division
// rounds toward zero; this adjusts for negative inputs.
// Mirrors upstream's NBASE weight floor semantics.
// (M0075-0005.)
func floorDiv4(x int) int {
	if x >= 0 {
		return x / 4
	}
	return -((-x + 3) / 4)
}

// firstNBaseDigitInt64 mirrors nbaseWeightAndFirstDigit's
// NBASE first-digit extraction, but operates on the int64
// mantissa directly without decimal-string conversion.
// |absV| is the absolute mantissa, nd its decimal digit
// count, dscale the decimal scale, w the NBASE weight.
// (M0075-0005.)
func firstNBaseDigitInt64(absV int64, nd, dscale, w int) int {
	msbDecPos := nd - 1 - dscale
	posInNBASE := msbDecPos - 4*w // 0..3
	firstdigit := 0
	for i := 0; i <= posInNBASE; i++ {
		var d int
		if i < nd {
			// Extract i-th decimal digit from absV (MSB first).
			power := nd - 1 - i
			if power >= 0 && power < len(int64Pow10) {
				divisor := int64Pow10[power]
				d = int((absV / divisor) % 10)
			}
		}
		firstdigit = firstdigit*10 + d
	}
	return firstdigit
}

// numericDivScaleInt64 is the int64 mirror of numericDivScale.
// Computes the result scale via upstream's NBASE=10000 formula
// without decimal-string conversion. (M0075-0005.)
func numericDivScaleInt64(am, bm int64, da, db int) int {
	absA := am
	if absA < 0 {
		absA = -absA
	}
	absB := bm
	if absB < 0 {
		absB = -absB
	}
	if absA == 0 {
		// A zero dividend has weight 0 and first digit 0 (select_div_scale).
		return numericDivScale(new(big.Int), big.NewInt(bm), da, db)
	}
	ndA := decimalDigitCount(absA)
	ndB := decimalDigitCount(absB)
	msbA := ndA - 1 - da
	msbB := ndB - 1 - db
	wA := floorDiv4(msbA)
	wB := floorDiv4(msbB)
	fdA := firstNBaseDigitInt64(absA, ndA, da, wA)
	fdB := firstNBaseDigitInt64(absB, ndB, db, wB)
	qweight := wA - wB
	if fdA <= fdB {
		qweight--
	}
	rscale := numericMinSigDigits - qweight*4
	if da > rscale {
		rscale = da
	}
	if db > rscale {
		rscale = db
	}
	if rscale < 0 {
		rscale = 0
	}
	if rscale > numericMaxDisplayScale {
		rscale = numericMaxDisplayScale
	}
	return rscale
}

// numericDivInt64Fast computes a / b using int64 arithmetic
// when both operands are in the int64 lane and the shifted
// numerator fits in int64. Returns (result, ok); ok=false
// signals overflow — caller falls through to big.Int slow
// path. (M0075-0005.)
//
// Result-correctness invariant: when ok=true, the output
// must match numericDiv's big.Int slow path bit-for-bit.
// Pinned by TestNumericDivInt64FastVsBigPath fuzz.
func numericDivInt64Fast(a, b Datum) (Datum, bool) {
	am := a.NumericMantissaValue()
	bm := b.NumericMantissaValue()
	da, db := int(a.Scale), int(b.Scale)

	// Zero numerator: zero at select_div_scale's rscale, which still comes
	// from the divisor (a zero dividend has weight 0, first digit 0), not
	// max(da, db). The caller has already rejected a zero divisor. P0-E11.
	if am == 0 {
		zScale := numericDivScale(new(big.Int), big.NewInt(bm), da, db)
		return Datum{Kind: KindNumeric, Int: 0, Scale: int16(zScale)}, true
	}

	rscale := numericDivScaleInt64(am, bm, da, db)
	shift := rscale + db - da

	// Numerator scaling: am * 10^shift (or am / 10^|shift|).
	var num int64
	if shift > 0 {
		v, ok := mulInt64Pow10(am, shift)
		if !ok {
			return Datum{}, false
		}
		num = v
	} else if shift < 0 {
		s := -shift
		if s > 18 {
			return Datum{}, false
		}
		num = am / int64Pow10[s]
	} else {
		num = am
	}

	// Integer divide.
	q := num / bm
	rem := num % bm

	// Round half-away-from-zero (matches big.Int slow path).
	absRem := rem
	if absRem < 0 {
		absRem = -absRem
	}
	absB := bm
	if absB < 0 {
		absB = -absB
	}

	if absRem != 0 && 2*absRem >= absB {
		// 2*absRem could in theory overflow if absRem is near MaxInt64/2;
		// guard against it.
		if absRem > math.MaxInt64/2 {
			// Overflow boundary; defer to big.Int.
			return Datum{}, false
		}
		if q == 0 {
			// Sign of unrepresentable quotient comes from num*bm.
			if (num < 0) != (bm < 0) {
				q = -1
			} else {
				q = 1
			}
		} else if q > 0 {
			q++
		} else {
			q--
		}
	}

	return Datum{Kind: KindNumeric, Int: q, Scale: int16(rscale)}, true
}

// numericDiv computes a / b with PostgreSQL-compatible result
// scale. Mirrors `select_div_scale` (postgres/src/backend/utils/adt/
// numeric.c:10135-10195):
//
//	rscale = max(NUMERIC_MIN_SIG_DIGITS - qweight, dscale_a, dscale_b, 0)
//	rscale = min(rscale, NUMERIC_MAX_DISPLAY_SCALE)
//
// where qweight = (weight_a - weight_b) - (firstdigit_a <=
// firstdigit_b ? 1 : 0). With our DEC_DIGITS = 1 (decimal model),
// upstream's `qweight*DEC_DIGITS` collapses to qweight.
//
// Quotient is rounded half-away-from-zero, matching upstream's
// `div_var` with rounding=true. Division by zero raises 22012.
//
// M0075-0005: int64 fast-path skips big.Int allocation when
// both operands are in the int64 lane and the shifted
// numerator fits in int64. Covers the dominant TPC-H avg/sum
// hot path (Q1, Q3, Q5, Q14).
// numericMod is numeric_mod / mod_var (numeric.c): x - trunc(x / y) * y,
// computed exactly. With both mantissas aligned to the larger display scale
// the result is the remainder of the aligned integers — truncating division,
// so the result takes the dividend's sign — at that scale, PG's
// max(xdscale, ydscale). M0146-0044.
func numericMod(a, b Datum, pos int) (Datum, error) {
	sa, sb := numericSpecialOf(a), numericSpecialOf(b)
	if sa == numNaN || sb == numNaN {
		return NewStringDatum("NaN"), nil
	}
	if sb == numFinite && numericMant(b).Sign() == 0 {
		return Datum{}, &ExecError{Code: "22012", Message: "division by zero"} // numeric_div/numeric_mod: no errposition
	}
	if sa != numFinite {
		return NewStringDatum("NaN"), nil
	}
	if sb != numFinite {
		return a, nil
	}
	bm := numericMant(b)
	am, bmAligned, scale := alignNumericBig(numericMant(a), a.Scale, bm, b.Scale)
	r := new(big.Int).Rem(am, bmAligned)
	return newNumeric(r, int(scale)), nil
}

func numericDiv(a, b Datum, pos int) (Datum, error) {
	if !isBigNumeric(a) && !isBigNumeric(b) {
		bmFast := b.NumericMantissaValue()
		if bmFast == 0 {
			return Datum{}, &ExecError{Code: "22012", Message: "division by zero"} // numeric_div/numeric_mod: no errposition
		}
		if d, ok := numericDivInt64Fast(a, b); ok {
			return d, nil
		}
	}
	if d, ok := numericDivUint128(a, b); ok {
		return d, nil
	}
	return numericDivBig(a, b, pos)
}

// numericDivUint128 is numericDiv for operands whose mantissa magnitudes fit
// a uint64 — either lane — when the shifted numerator fits 128 bits: two
// divisions by 64 bits and no big.Int (M0122-0012 slice 68: TPC-DS
// Q39's HAVING divides a 16-decimal stddev by a 16-decimal mean whose
// mantissa passes int64, and a ratio below 1 has 20 decimals, which pass a
// uint64). ok=false
// leaves the case to numericDivBig, including a zero divisor (which raises
// there) and a zero numerator. The result is numericDivBig's, digit and
// scale alike: the same select_div_scale rscale and half-away-from-zero
// rounding.
func numericDivUint128(a, b Datum) (Datum, bool) {
	ma, negA, ok := numericMagUint64(a)
	if !ok || ma == 0 {
		return Datum{}, false
	}
	mb, negB, ok := numericMagUint64(b)
	if !ok || mb == 0 {
		return Datum{}, false
	}
	da, db := int(a.Scale), int(b.Scale)
	w1, fd1 := nbaseWeightAndFirstDigitUint64(ma, da)
	w2, fd2 := nbaseWeightAndFirstDigitUint64(mb, db)
	qweight := w1 - w2
	if fd1 <= fd2 {
		qweight--
	}
	rscale := max(numericMinSigDigits-qweight*4, da, db, 0)
	rscale = min(rscale, numericMaxDisplayScale)
	shift := rscale + db - da
	if shift < 0 {
		return Datum{}, false
	}
	hi, lo, ok := scaleUint128(0, ma, shift)
	if !ok {
		return Datum{}, false
	}
	qhi, r := hi/mb, hi%mb
	q, r := bits.Div64(r, lo, mb)
	if r >= mb-r { // 2r >= mb: round half away from zero
		var carry uint64
		q, carry = bits.Add64(q, 1, 0)
		qhi += carry // below 2^64: with mb = 1 there is no remainder
	}
	return newNumericUint128(qhi, q, negA != negB, int16(rscale)), true
}

// scaleUint128 multiplies hi:lo by 10^k; ok=false when the product passes 128 bits.
func scaleUint128(hi, lo uint64, k int) (uint64, uint64, bool) {
	for k > 0 && hi|lo != 0 {
		p := pow10Uint64[min(k, len(pow10Uint64)-1)]
		k -= len(pow10Uint64) - 1
		over, h := bits.Mul64(hi, p)
		carry, l := bits.Mul64(lo, p)
		h, c := bits.Add64(h, carry, 0)
		if over != 0 || c != 0 {
			return 0, 0, false
		}
		hi, lo = h, l
	}
	return hi, lo, true
}

// newNumericUint128 is newNumeric for a magnitude of 128 bits.
func newNumericUint128(hi, lo uint64, neg bool, scale int16) Datum {
	if hi == 0 && lo <= math.MaxInt64 {
		v := int64(lo)
		if neg {
			v = -v
		}
		return Datum{Kind: KindNumeric, Int: v, Scale: scale}
	}
	if hi == 0 && neg && lo == 1<<63 {
		return Datum{Kind: KindNumeric, Int: math.MinInt64, Scale: scale}
	}
	var mag [16]byte
	binary.BigEndian.PutUint64(mag[:8], hi)
	binary.BigEndian.PutUint64(mag[8:], lo)
	zeros := bits.LeadingZeros64(hi) / 8
	if hi == 0 {
		zeros = 8 + bits.LeadingZeros64(lo)/8
	}
	buf := make([]byte, 1+16-zeros)
	if neg {
		buf[0] = 0x80
	}
	copy(buf[1:], mag[zeros:])
	return Datum{Kind: KindNumeric, Flags: flagBigNumeric, Scale: scale, Int: int64(len(buf)), Buf: buf}
}

// numericAddUint128 is a + b, or a - b, if the mantissas and the result fit 128 bits. A
// quotient has at least 16 significant digits, so its sums do not fit an int64.
func numericAddUint128(a, b Datum, sub bool) (Datum, bool) {
	ha, la, negA, okA := numericMagUint128(a)
	hb, lb, negB, okB := numericMagUint128(b)
	if a.Scale < b.Scale {
		ha, la, okA = scaleIfUint128(ha, la, int(b.Scale-a.Scale), okA)
	} else {
		hb, lb, okB = scaleIfUint128(hb, lb, int(a.Scale-b.Scale), okB)
	}
	if !okA || !okB {
		return Datum{}, false
	}
	scale := max(a.Scale, b.Scale)
	if negA == (negB != sub) {
		lo, carry := bits.Add64(la, lb, 0)
		hi, carry := bits.Add64(ha, hb, carry)
		return newNumericUint128(hi, lo, negA, scale), carry == 0
	}
	if ha < hb || ha == hb && la < lb {
		ha, la, hb, lb, negA = hb, lb, ha, la, !negA
	}
	lo, borrow := bits.Sub64(la, lb, 0)
	hi, _ := bits.Sub64(ha, hb, borrow)
	return newNumericUint128(hi, lo, negA, scale), true
}

func scaleIfUint128(hi, lo uint64, k int, ok bool) (uint64, uint64, bool) {
	if !ok || k == 0 {
		return hi, lo, ok
	}
	return scaleUint128(hi, lo, k)
}

// numericCmpUint128 compares numerics whose mantissas fit 128 bits: a quotient with 20
// decimals does not fit an int64, and to compare it with a constant took a power
// of ten and a product of big.Int.
func numericCmpUint128(a, b Datum) (int, bool) {
	ha, la, negA, okA := numericMagUint128(a)
	hb, lb, negB, okB := numericMagUint128(b)
	if !okA || !okB {
		return 0, false
	}
	negA, negB = negA && ha|la != 0, negB && hb|lb != 0
	if negA != negB {
		if negA {
			return -1, true
		}
		return 1, true
	}
	c, fits := 0, true
	if up := int(a.Scale) - int(b.Scale); up > 0 {
		if hb, lb, fits = scaleUint128(hb, lb, up); !fits {
			c = -1 // b passes 128 bits, a does not
		}
	} else if ha, la, fits = scaleUint128(ha, la, -up); !fits {
		c = 1
	}
	if fits {
		if c = cmp.Compare(ha, hb); c == 0 {
			c = cmp.Compare(la, lb)
		}
	}
	if negA {
		c = -c
	}
	return c, true
}

// numericMagUint128 is numericMagUint64 for 128 bits.
func numericMagUint128(d Datum) (hi, lo uint64, neg bool, ok bool) {
	if lo, neg, ok = numericMagUint64(d); ok {
		return 0, lo, neg, true
	}
	buf := d.bigNumericPayload()
	if len(buf) == 0 || len(buf) > 17 {
		return 0, 0, false, false
	}
	for _, c := range buf[1:] {
		hi, lo = hi<<8|lo>>56, lo<<8|uint64(c)
	}
	return hi, lo, buf[0]&0x80 != 0, true
}

// numericMagUint64 returns the magnitude and sign of a numeric's mantissa
// when the magnitude fits a uint64, in either lane. A big-lane payload is
// read in place — the sign byte and big-endian magnitude NewNumericBigDatum
// writes, the encoding NumericBigValue decodes — without building a big.Int.
func numericMagUint64(d Datum) (mag uint64, neg bool, ok bool) {
	if !isBigNumeric(d) {
		m := d.NumericMantissaValue()
		if m < 0 {
			return uint64(-(m + 1)) + 1, true, true
		}
		return uint64(m), false, true
	}
	buf := d.bigNumericPayload()
	if len(buf) == 0 || len(buf) > 9 {
		return 0, false, false
	}
	for _, c := range buf[1:] {
		mag = mag<<8 | uint64(c)
	}
	return mag, buf[0]&0x80 != 0, true
}

// numericDivBig is numericDiv's big.Int path, for any operands.
// bigNumericOne is the constant 1, read only.
var bigNumericOne = big.NewInt(1)

func numericDivBig(a, b Datum, pos int) (Datum, error) {
	bm := numericMant(b)
	if bm.Sign() == 0 {
		return Datum{}, &ExecError{Code: "22012", Message: "division by zero"} // numeric_div/numeric_mod: no errposition
	}
	am := numericMant(a)
	da, db := int(a.Scale), int(b.Scale)
	if am.Sign() == 0 {
		// Zero numerator: zero at select_div_scale's rscale (P0-E11).
		return newNumeric(new(big.Int).SetInt64(0), numericDivScale(am, bm, da, db)), nil
	}

	rscale := numericDivScale(am, bm, da, db)

	// shift = rscale + db - da; multiply numerator by 10^shift so
	// integer division produces a quotient with `rscale` fractional
	// digits.
	shift := rscale + db - da
	num := am // numericMant's result is this call's own: scale it in place
	if shift > 0 {
		num.Mul(num, pow10Big(shift))
	} else if shift < 0 {
		num.Quo(num, pow10Big(-shift))
	}

	q, rem := new(big.Int).QuoRem(num, bm, new(big.Int))
	// Round half-away-from-zero. With Go's Quo/QuoRem semantics
	// (truncated division), the sign of `rem` matches the sign of
	// `num`. We compare 2*|rem| against |bm|, in rem's own storage.
	rem.Abs(rem)
	rem.Lsh(rem, 1)
	if rem.CmpAbs(bm) >= 0 {
		// Increment magnitude by 1, preserving sign of q. When q
		// is zero, the resulting sign comes from num*bm.
		neg := q.Sign() < 0
		if q.Sign() == 0 {
			neg = (num.Sign() < 0) != (bm.Sign() < 0)
		}
		if neg {
			q.Sub(q, bigNumericOne)
		} else {
			q.Add(q, bigNumericOne)
		}
	}

	return newNumeric(q, rscale), nil
}

// numericDivScale implements upstream's select_div_scale rule
// (postgres/src/backend/utils/adt/numeric.c:10135-10195). Upstream
// works in NBASE=10000 (DEC_DIGITS=4 decimal digits per NBASE
// digit), so we mirror that conversion exactly: convert each
// operand's decimal mantissa+dscale to its NBASE weight and first
// NBASE digit, then apply the upstream formula
//
//	rscale = max(NUMERIC_MIN_SIG_DIGITS(16) - qweight*4, da, db, 0)
//
// where qweight = (weight1_NBASE - weight2_NBASE) - (firstdigit1_NBASE
// <= firstdigit2_NBASE ? 1 : 0). Using NBASE=10000 (not our internal
// decimal model with DEC_DIGITS=1) is necessary because the formula
// counts NBASE-aligned significant chunks, not single decimal digits
// — a 70/6 division (Q1's avg) has weight1_NBASE=weight2_NBASE=0 in
// NBASE because both fit in one NBASE digit, giving rscale=16; in a
// pure decimal model the weights differ by 1 and rscale would land
// at 15.
func numericDivScale(am, bm *big.Int, da, db int) int {
	w1, fd1 := nbaseWeightAndFirstDigit(am, da)
	w2, fd2 := nbaseWeightAndFirstDigit(bm, db)
	qweight := w1 - w2
	if fd1 <= fd2 {
		qweight--
	}
	rscale := numericMinSigDigits - qweight*4
	if da > rscale {
		rscale = da
	}
	if db > rscale {
		rscale = db
	}
	if rscale < 0 {
		rscale = 0
	}
	if rscale > numericMaxDisplayScale {
		rscale = numericMaxDisplayScale
	}
	return rscale
}

// nbaseWeightAndFirstDigit converts a value `|mantissa| * 10^-dscale` into
// upstream's NumericVar weight + first NBASE digit. NBASE is 10000 — each
// NBASE digit packs 4 consecutive decimal digits.
//
// The MSB of the value sits at decimal position `nd - 1 - dscale` (where nd =
// number of decimal digits). That MSB falls into NBASE digit at position
// floor(MSBPos / 4). The first NBASE digit's value is the 4-decimal-digit
// chunk aligned to that NBASE position, i.e. the value's leading
// MSBPos - 4*weight + 1 decimal digits.
//
// It works from the digit count and one division instead of the mantissa's
// decimal string (M0122-0012 slice 67: two Text(10) conversions per numeric
// division were TPC-DS Q39's HAVING filter's largest cost).
func nbaseWeightAndFirstDigit(mant *big.Int, dscale int) (weight, firstdigit int) {
	if mant.Sign() == 0 {
		return 0, 0
	}
	abs := mant
	if mant.Sign() < 0 {
		abs = new(big.Int).Neg(mant)
	}
	if abs.IsUint64() {
		return nbaseWeightAndFirstDigitUint64(abs.Uint64(), dscale)
	}
	nd := decimalDigitsBig(abs)
	msbDecPos := nd - 1 - dscale
	weight = msbDecPos / 4
	if msbDecPos < 0 && msbDecPos%4 != 0 {
		// Floor-div: Go's integer division rounds toward zero,
		// but upstream's weight uses floor for negative exponents.
		weight--
	}
	lead := msbDecPos - 4*weight + 1 // 1..4 leading decimal digits
	if lead >= nd {
		// Fewer digits than the chunk: the chunk is the whole value,
		// padded with zeros on the right.
		return weight, int(new(big.Int).Mul(abs, pow10Big(lead-nd)).Int64())
	}
	return weight, int(new(big.Int).Quo(abs, pow10Big(nd-lead)).Int64())
}

// nbaseWeightAndFirstDigitUint64 is nbaseWeightAndFirstDigit for a nonzero
// magnitude that fits a uint64.
func nbaseWeightAndFirstDigitUint64(u uint64, dscale int) (weight, firstdigit int) {
	nd := decimalDigitsUint64(u)
	msbDecPos := nd - 1 - dscale
	weight = msbDecPos / 4
	if msbDecPos < 0 && msbDecPos%4 != 0 {
		weight--
	}
	lead := msbDecPos - 4*weight + 1
	if lead >= nd {
		return weight, int(u * pow10Uint64[lead-nd])
	}
	return weight, int(u / pow10Uint64[nd-lead])
}

// numericCmp compares two numeric values, returning -1/0/+1.
// Aligning scales in advance avoids cross-scale precision loss.
//
// M0074-0006: int64 fast-path skips big.Int allocation when
// both operands are in the int64 lane (Big == nil) and the
// aligned mantissas don't overflow int64. TPC-H NUMERIC(15,2)
// columns all fit easily; on Q5 this eliminates ~5.86 % flat
// CPU previously consumed by numericMant's per-call big.Int
// allocation.
func numericCmp(a, b Datum) (int, error) {
	if !isBigNumeric(a) && !isBigNumeric(b) {
		if cmp, ok := numericCmpInt64Fast(a.NumericMantissaValue(), a.Scale,
			b.NumericMantissaValue(), b.Scale); ok {
			return cmp, nil
		}
		// Fall through to big.Int slow path on overflow.
	}
	if cmp, ok := numericCmpUint128(a, b); ok {
		return cmp, nil
	}
	am, bm, _ := alignNumericBig(numericMant(a), a.Scale, numericMant(b), b.Scale)
	switch am.Cmp(bm) {
	case -1:
		return -1, nil
	case 1:
		return 1, nil
	}
	return 0, nil
}
