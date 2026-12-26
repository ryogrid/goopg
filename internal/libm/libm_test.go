package libm

import (
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
)

// testdata/glibc.txt has calls of glibc 2.39: function, arguments, result.
// Calls whose result glibc itself does not round correctly are left out.
func TestResultsAreThoseOfGlibc(t *testing.T) {
	one := map[string]func(float64) float64{"exp": Exp, "log": Log, "log10": Log10, "sin": Sin, "cos": Cos, "tan": Tan,
		"asin": Asin, "acos": Acos, "atan": Atan, "cbrt": Cbrt, "sinh": Sinh, "cosh": Cosh, "tanh": Tanh,
		"asinh": Asinh, "acosh": Acosh, "atanh": Atanh}
	data, err := os.ReadFile("testdata/glibc.txt")
	if err != nil {
		t.Fatal(err)
	}
	number := func(s string) (f float64) {
		if _, err := fmt.Sscan(s, &f); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
		return f
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, line := range lines {
		f := strings.Fields(line)
		x, y, want := number(f[1]), number(f[2]), number(f[3])
		var got float64
		switch f[0] {
		case "pow":
			got = Pow(x, y)
		case "atan2":
			got = Atan2(x, y)
		default:
			got = one[f[0]](x)
		}
		if got != want {
			t.Errorf("%s(%v, %v) = %v, glibc has %v", f[0], x, y, got, want)
		}
	}
	if len(lines) < 500 {
		t.Errorf("only %d calls", len(lines))
	}
}

func TestSpecialValues(t *testing.T) {
	inf, nan := math.Inf(1), math.NaN()
	for i, c := range []struct{ got, want float64 }{
		{Exp(inf), inf}, {Exp(-inf), 0}, {Exp(nan), nan}, {Exp(0), 1}, {Exp(1000), inf}, {Exp(-1000), 0},
		{Exp(-745), 5e-324}, {Log(0), -inf}, {Log(-1), nan}, {Log(inf), inf}, {Log(1), 0}, {Log10(1000), 3}, {Log10(0), -inf},
		{Pow(2, 10), 1024}, {Pow(-2, 3), -8}, {Pow(-2, 0.5), nan}, {Pow(0, -1), inf}, {Pow(10, 308), 1e308}, {Pow(10, -323), 1e-323},
		{Pow(-10, 309), -inf}, {Pow(nan, 0), 1}, {Pow(inf, -1), 0}, {Sin(0), 0}, {Cos(0), 1}, {Sin(inf), nan}, {Tan(nan), nan},
		{Asin(1), math.Pi / 2}, {Asin(2), nan}, {Acos(-1), math.Pi}, {Acos(1), 0}, {Atan(inf), math.Pi / 2},
		{Atan2(0, -1), math.Pi}, {Atan2(1, 0), math.Pi / 2}, {Atan2(1e-300, 1e300), 0}, {Cbrt(-inf), -inf}, {Cbrt(-8), -2},
		{Sinh(1000), inf}, {Cosh(-1000), inf}, {Tanh(-1000), -1}, {Acosh(1), 0}, {Acosh(0.5), nan}, {Atanh(1), inf}, {Asinh(-inf), -inf},
	} {
		if c.got != c.want && !(math.IsNaN(c.got) && math.IsNaN(c.want)) {
			t.Errorf("%d: %v, want %v", i, c.got, c.want)
		}
	}
	if got := Sin(1e22); got != -0.8522008497671888 {
		t.Errorf("sin(1e22) = %v", got)
	}
}
