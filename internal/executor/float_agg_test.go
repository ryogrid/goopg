package executor

import (
	"errors"
	"math"
	"testing"
)

// Partial states over pairs give the results of one state, and an empty one
// changes nothing.
func TestCombineRegr(t *testing.T) {
	var whole, empty aggRuntime
	parts := make([]aggRuntime, 3)
	for i := range 100 {
		x, y := float64(i%17)+1e6, float64(i*i%23)
		if err := errors.Join(whole.accumRegr(y, x), parts[i%3].accumRegr(y, x)); err != nil {
			t.Fatal(err)
		}
	}
	got := empty
	for _, p := range append(parts, empty) {
		if err := got.combineRegr(&p); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"regr_count", "regr_avgx", "regr_avgy", "regr_sxx", "regr_syy", "regr_sxy",
		"covar_pop", "covar_samp", "regr_r2", "regr_slope", "regr_intercept", "corr"} {
		a, _ := floatAggValue(got.finishRegr(name), isFloat8)
		b, _ := floatAggValue(whole.finishRegr(name), isFloat8)
		if math.Abs(a-b) > 1e-9*math.Abs(b) {
			t.Errorf("%s: %v from parts, %v from one state", name, a, b)
		}
	}
}

func TestFloatAggValue(t *testing.T) {
	for _, s := range []string{"0.1", "-7.1", "123456789.123456789", "1e300", "5e-324", "9007199254740993", "-0", "0.30000000000000004"} {
		d := floatTextDatum(s)
		got, ok := floatAggValue(d, isFloat8)
		if want := aggDatumToFloat64(d); !ok || math.Float64bits(got) != math.Float64bits(want) {
			t.Errorf("%s: %v, want %v", s, got, want)
		}
	}
	if _, ok := floatAggValue(NewStringDatum("a"), isFloat8); ok {
		t.Error("a is no number")
	}
}
