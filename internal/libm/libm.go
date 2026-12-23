// Package libm has the functions of the C library's libm that PostgreSQL's float8
// functions call, with glibc's results to the last digit. Go's math package has
// other approximations, and a float8 is printed with all its digits.
//
// glibc rounds exp, log, pow, sin, cos, tan, asin, acos, atan and atan2 correctly
// in all but very few cases (its errors stay below 0.56 units of the last place).
// They are computed here with twice the precision and then rounded. The others
// follow glibc's formulas, whose errors are larger.
package libm

import (
	"math"
	"math/big"
	"sync"
)

// dd is the unevaluated sum hi + lo, with |lo| at most half a unit of hi's last
// place.
type dd struct{ hi, lo float64 }

func twoSum(a, b float64) dd {
	s := a + b
	t := s - a
	return dd{s, (a - (s - t)) + (b - t)}
}

func quickTwoSum(a, b float64) dd {
	s := a + b
	return dd{s, b - (s - a)}
}

func (a dd) add(b dd) dd {
	s, t := twoSum(a.hi, b.hi), twoSum(a.lo, b.lo)
	s = quickTwoSum(s.hi, s.lo+t.hi)
	return quickTwoSum(s.hi, s.lo+t.lo)
}

func (a dd) neg() dd        { return dd{-a.hi, -a.lo} }
func (a dd) sub(b dd) dd    { return a.add(b.neg()) }
func (a dd) value() float64 { return a.hi + a.lo }

func (a dd) mul(b dd) dd {
	p := a.hi * b.hi
	e := math.FMA(a.hi, b.hi, -p)
	return quickTwoSum(p, e+(a.hi*b.lo+a.lo*b.hi))
}

func (a dd) times(f float64) dd {
	p := a.hi * f
	e := math.FMA(a.hi, f, -p)
	return quickTwoSum(p, e+a.lo*f)
}

func (a dd) div(b dd) dd {
	q1 := a.hi / b.hi
	r := a.sub(b.times(q1))
	q2 := r.hi / b.hi
	r = r.sub(b.times(q2))
	return quickTwoSum(q1, q2).add(dd{r.hi / b.hi, 0})
}

// scale multiplies by a power of two, which is exact.
func (a dd) scale(f float64) dd { return dd{a.hi * f, a.lo * f} }

func (a dd) sqrt() dd {
	if a.hi <= 0 {
		return dd{}
	}
	s := math.Sqrt(a.hi)
	r := a.sub(dd{s, 0}.mul(dd{s, 0}))
	q := r.hi / (2 * s)
	out := quickTwoSum(s, q)
	r = a.sub(out.mul(out))
	return out.add(dd{r.hi / (2 * s), 0})
}

var (
	ln2     = dd{0.6931471805599453, 2.319046813846299616e-17}
	ln2Tail = 5.707708438416212e-34
	pio2    = dd{1.5707963267948966, 6.123233995736766e-17}
	pi      = dd{3.141592653589793, 1.2246467991473532e-16}

	// 1/n! from n = 3 on, and 1/(2n+1)! and 1/(2n)! with alternating signs.
	expTerms, sinTerms, cosTerms = seriesTerms()
)

func seriesTerms() (exp, sin, cos []dd) {
	f := dd{0.5, 0}
	for n := 3; n <= 28; n++ {
		f = f.div(dd{float64(n), 0})
		if n <= 12 {
			exp = append(exp, f)
		}
		t := f
		if n%4 >= 2 {
			t = f.neg()
		}
		if n%2 == 1 {
			sin = append(sin, t)
		} else {
			cos = append(cos, t)
		}
	}
	return exp, sin, cos
}

// expDD is e^x for |x| < 800, apart from the factor 2^k.
func expDD(x dd) (r dd, k int) {
	const squarings = 7
	n := math.RoundToEven(x.hi / ln2.hi)
	t := x.sub(ln2.times(n))
	t = t.sub(dd{ln2Tail * n, 0}).scale(1.0 / (1 << squarings))
	sum := expTerms[len(expTerms)-1]
	for i := len(expTerms) - 2; i >= 0; i-- {
		sum = sum.mul(t).add(expTerms[i])
	}
	// e^t - 1 is squared without the 1, which would cost its last digits.
	sq := t.mul(t)
	sum = t.add(sq.scale(0.5)).add(sq.mul(t).mul(sum))
	for range squarings {
		sum = sum.scale(2).add(sum.mul(sum))
	}
	return sum.add(dd{1, 0}), int(n)
}

// ldexpDD rounds x * 2^k once, also if the result is subnormal.
func ldexpDD(x dd, k int) float64 {
	if k > -1000 {
		return math.Ldexp(x.value(), k)
	}
	if x.lo != 0 { // round to odd, so that the second rounding is right
		hi := x.hi
		if b := math.Float64bits(hi); b&1 == 0 {
			if (x.lo > 0) == (hi > 0) {
				hi = math.Float64frombits(b + 1)
			} else {
				hi = math.Float64frombits(b - 1)
			}
		}
		x.hi = hi
	}
	return math.Ldexp(x.hi, k)
}

// Exp is exp.
func Exp(x float64) float64 {
	switch {
	case math.IsNaN(x) || math.IsInf(x, 1):
		return x
	case x > 710:
		return math.Inf(1)
	case x < -746:
		return 0
	case x == 0:
		return 1
	}
	r, k := expDD(dd{x, 0})
	return ldexpDD(r, k)
}

// logDD is the logarithm of a finite positive x.
func logDD(x float64) dd {
	m, e := math.Frexp(x)
	if m < math.Sqrt2/2 {
		m, e = 2*m, e-1
	}
	y := dd{}
	if m != 1 {
		// Newton: y + (m - e^y) / e^y, twice if m is so near 1 that math.Log is
		// not good to its last place.
		y = dd{math.Log(m), 0}
		for range 2 {
			p, k := expDD(y)
			p = p.scale(math.Ldexp(1, k))
			y = y.add(dd{m, 0}.sub(p).div(p))
		}
	}
	if e != 0 {
		y = y.add(ln2.times(float64(e))).add(dd{ln2Tail * float64(e), 0})
	}
	return y
}

// Log is log.
func Log(x float64) float64 {
	if x == 0 || !(x > 0) || math.IsInf(x, 1) {
		return math.Log(x)
	}
	return logDD(x).value()
}

// Log10 is log10 (e_log10.c).
func Log10(x float64) float64 {
	const (
		ivln10 = 4.34294481903251816668e-01
		hi     = 3.01029995663611771306e-01
		lo     = 3.69423907715893078616e-13
	)
	if x == 0 || !(x > 0) || math.IsInf(x, 1) {
		return math.Log10(x)
	}
	m, k := math.Frexp(x)
	m, k = 2*m, k-1
	i := 0
	if k < 0 {
		i = 1
		m /= 2
	}
	y := float64(k + i)
	z := float64(y*lo) + float64(ivln10*Log(m))
	return z + float64(y*hi)
}

// Pow is pow for a finite x, and y with x^y defined.
func Pow(x, y float64) float64 {
	if x == 0 || y == 0 || x == 1 || math.IsNaN(x) || math.IsNaN(y) || math.IsInf(x, 0) || math.IsInf(y, 0) {
		return math.Pow(x, y)
	}
	sign := 1.0
	if x < 0 {
		if y != math.Trunc(y) {
			return math.NaN()
		}
		if math.Mod(y, 2) != 0 {
			sign = -1
		}
		x = -x
	}
	l := logDD(x)
	if p := l.hi * y; p > 710 {
		return math.Inf(int(sign))
	} else if p < -746 {
		return math.Copysign(0, sign)
	}
	r, k := expDD(l.times(y))
	return sign * ldexpDD(r, k)
}

// piBits is pi with enough digits to reduce any float64.
var piBits = sync.OnceValue(func() *big.Float {
	const prec = 1280
	// Machin: pi/4 = 4 atan(1/5) - atan(1/239)
	atanInverse := func(n int64) *big.Float {
		x := new(big.Float).SetPrec(prec).Quo(big.NewFloat(1), big.NewFloat(float64(n)))
		x.SetPrec(prec).Quo(new(big.Float).SetPrec(prec).SetInt64(1), new(big.Float).SetPrec(prec).SetInt64(n))
		square := new(big.Float).SetPrec(prec).SetInt64(n * n)
		sum, term := new(big.Float).SetPrec(prec), new(big.Float).SetPrec(prec).Set(x)
		for i := int64(0); term.Sign() != 0 && term.MantExp(nil) > -prec; i++ {
			t := new(big.Float).SetPrec(prec).Quo(term, new(big.Float).SetPrec(prec).SetInt64(2*i+1))
			if i%2 == 1 {
				t.Neg(t)
			}
			sum.Add(sum, t)
			term.Quo(term, square)
		}
		return sum
	}
	sum := atanInverse(5)
	sum.Mul(sum, new(big.Float).SetPrec(prec).SetInt64(4))
	sum.Sub(sum, atanInverse(239))
	return sum.Mul(sum, new(big.Float).SetPrec(prec).SetInt64(4))
})

// reduce returns x - n*pi/2, at most pi/4 from 0, and the last two bits of n.
func reduce(x float64) (dd, int) {
	if math.Abs(x) <= math.Pi/4 {
		return dd{x, 0}, 0
	}
	half := new(big.Float).SetPrec(1280).Quo(piBits(), big.NewFloat(2))
	q := new(big.Float).SetPrec(1280).Quo(new(big.Float).SetPrec(1280).SetFloat64(x), half)
	q.Add(q, new(big.Float).SetFloat64(math.Copysign(0.5, x)))
	n, _ := q.Int(nil)
	r := new(big.Float).SetPrec(1280).SetFloat64(x)
	r.Sub(r, half.Mul(half, new(big.Float).SetPrec(1280).SetInt(n)))
	hi, _ := r.Float64()
	lo, _ := r.Sub(r, new(big.Float).SetFloat64(hi)).Float64()
	return dd{hi, lo}, int(new(big.Int).And(n, big.NewInt(3)).Int64())
}

// sinCosDD is the sine and the cosine of |x| <= pi/4 and little more.
func sinCosDD(x dd) (sin, cos dd) {
	sq := x.mul(x)
	s, c := sinTerms[len(sinTerms)-1], cosTerms[len(cosTerms)-1]
	for i := len(sinTerms) - 2; i >= 0; i-- {
		s = s.mul(sq).add(sinTerms[i])
	}
	for i := len(cosTerms) - 2; i >= 0; i-- {
		c = c.mul(sq).add(cosTerms[i])
	}
	return x.add(x.mul(sq).mul(s)), dd{1, 0}.sub(sq.scale(0.5)).add(sq.mul(sq).mul(c))
}

func sinCos(x float64) (sin, cos dd) {
	r, n := reduce(x)
	s, c := sinCosDD(r)
	switch n {
	case 1:
		return c, s.neg()
	case 2:
		return s.neg(), c.neg()
	case 3:
		return c.neg(), s
	}
	return s, c
}

// Sin is sin.
func Sin(x float64) float64 {
	if x == 0 || math.IsNaN(x) || math.IsInf(x, 0) {
		return math.Sin(x)
	}
	s, _ := sinCos(x)
	return s.value()
}

// Cos is cos.
func Cos(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return math.Cos(x)
	}
	_, c := sinCos(x)
	return c.value()
}

// Tan is tan.
func Tan(x float64) float64 {
	if x == 0 || math.IsNaN(x) || math.IsInf(x, 0) {
		return math.Tan(x)
	}
	s, c := sinCos(x)
	return s.div(c).value()
}

// angle returns the angle whose sine and cosine are s and c times a common
// factor, y being near it: sin(angle - y) = s cos y - c sin y.
func angle(y float64, s, c dd) dd {
	sy, cy := sinCos(y)
	return dd{y, 0}.add(s.mul(cy).sub(c.mul(sy)))
}

// Asin is asin.
func Asin(x float64) float64 {
	if x == 0 || !(math.Abs(x) < 1) {
		return math.Asin(x)
	}
	c := dd{1, 0}.sub(dd{x, 0}.mul(dd{x, 0})).sqrt()
	return angle(math.Atan2(x, c.hi), dd{x, 0}, c).value()
}

// Acos is acos.
func Acos(x float64) float64 {
	if !(math.Abs(x) < 1) {
		return math.Acos(x)
	}
	s := dd{1, 0}.sub(dd{x, 0}.mul(dd{x, 0})).sqrt()
	return angle(math.Atan2(s.hi, x), s, dd{x, 0}).value()
}

// Atan is atan.
func Atan(x float64) float64 { return Atan2(x, 1) }

// Atan2 is atan2.
func Atan2(y, x float64) float64 {
	a := math.Atan2(y, x)
	if y == 0 || x == 0 || math.IsNaN(a) || math.IsInf(x, 0) || math.IsInf(y, 0) {
		return a
	}
	// The factor that makes sine and cosine of them.
	_, ey := math.Frexp(y)
	_, ex := math.Frexp(x)
	if ey-ex > 80 {
		return a
	}
	if ex-ey > 80 {
		if x < 0 {
			return a
		}
		return y / x
	}
	e := -max(ex, ey)
	s, c := dd{math.Ldexp(y, e), 0}, dd{math.Ldexp(x, e), 0}
	h := s.mul(s).add(c.mul(c)).sqrt()
	return angle(a, s.div(h), c.div(h)).value()
}
