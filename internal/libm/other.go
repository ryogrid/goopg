package libm

import "math"

// Cbrt is cbrt (s_cbrt.c).
func Cbrt(x float64) float64 {
	if x == 0 || math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	xm, xe := math.Frexp(math.Abs(x))
	u := 0.354895765043919860 + float64((1.50819193781584896-
		float64((2.11499494167371287-
			float64((2.4469312256353444-
				float64((1.83469277483613086-
					float64((0.784932344976639262-float64(0.145263899385486367*xm))*xm))*
					xm))*
				xm))*
			xm))*
		xm)
	t2 := float64(u*u) * u
	factor := [5]float64{0.6299605249474365, 0.7937005259840997, 1, 1.2599210498948732, 1.5874010519681996}
	ym := float64(u*(t2+float64(2.0*xm))) / (float64(2.0*t2) + xm) * factor[2+xe%3]
	return math.Copysign(math.Ldexp(ym, xe/3), x)
}

// Sinh is sinh (e_sinh.c).
func Sinh(x float64) float64 {
	h := math.Copysign(0.5, x)
	switch a := math.Abs(x); {
	case math.IsNaN(x) || math.IsInf(x, 0) || a < 0x1p-28:
		return x
	case a < 22:
		t := math.Expm1(a)
		if a < 1 {
			return h * (2.0*t - t*t/(t+1))
		}
		return h * (t + t/(t+1))
	case a < 709.78:
		return h * Exp(a)
	case a <= 710.4758600739439:
		w := Exp(0.5 * a)
		return h * w * w
	}
	return math.Copysign(math.Inf(1), x)
}

// Cosh is cosh (e_cosh.c).
func Cosh(x float64) float64 {
	switch a := math.Abs(x); {
	case math.IsNaN(x):
		return x
	case a < 0.5*math.Ln2:
		t := math.Expm1(a)
		w := 1 + t
		if a < 0x1p-55 {
			return w
		}
		return 1 + (t*t)/(w+w)
	case a < 22:
		t := Exp(a)
		return 0.5*t + 0.5/t
	case a < 709.78:
		return 0.5 * Exp(a)
	case a <= 710.4758600739439:
		w := Exp(0.5 * a)
		return 0.5 * w * w
	}
	return math.Inf(1)
}

// Tanh is tanh (s_tanh.c).
func Tanh(x float64) float64 {
	z := 1.0
	switch a := math.Abs(x); {
	case math.IsNaN(x) || x == 0:
		return x
	case a < 0x1p-55:
		return x * (1 + x)
	case a >= 22:
	case a >= 1:
		t := math.Expm1(2 * a)
		z = 1 - 2/(t+2)
	default:
		t := math.Expm1(-2 * a)
		z = -t / (t + 2)
	}
	return math.Copysign(z, x)
}

// Asinh is asinh (s_asinh.c).
func Asinh(x float64) float64 {
	a := math.Abs(x)
	switch {
	case math.IsNaN(x) || math.IsInf(x, 0) || a < 0x1p-28:
		return x
	case a > 0x1p28:
		a = Log(a) + math.Ln2
	case a > 2:
		a = Log(2*a + 1/(math.Sqrt(x*x+1)+a))
	default:
		t := x * x
		a = math.Log1p(a + t/(1+math.Sqrt(1+t)))
	}
	return math.Copysign(a, x)
}

// Acosh is acosh (e_acosh.c).
func Acosh(x float64) float64 {
	switch {
	case x < 1 || math.IsNaN(x):
		return math.NaN()
	case x == 1:
		return 0
	case x >= 0x1p28:
		return Log(x) + math.Ln2
	case x > 2:
		return Log(2*x - 1/(x+math.Sqrt(x*x-1)))
	}
	t := x - 1
	return math.Log1p(t + math.Sqrt(2*t+t*t))
}

// Atanh is atanh (e_atanh.c).
func Atanh(x float64) float64 {
	a := math.Abs(x)
	switch {
	case !(a < 1) || a < 0x1p-28:
		return math.Atanh(x)
	case a < 0.5:
		t := a + a
		a = 0.5 * math.Log1p(t+t*a/(1-a))
	default:
		a = 0.5 * math.Log1p((a+a)/(1-a))
	}
	return math.Copysign(a, x)
}
