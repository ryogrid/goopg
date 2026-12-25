package executor

import (
	"math"
	"math/big"
	"testing"
)

func TestAppendValueTextOfNumeric(t *testing.T) {
	values := []Datum{{Kind: KindNumeric, Flags: flagNegativeZero}, NewNumericBigDatum(new(big.Int).Lsh(big.NewInt(-3), 70), 5)}
	for _, m := range []int64{0, 5, -5, 100, -12345, math.MaxInt64, math.MinInt64} {
		for _, scale := range []int16{0, 1, 2, 5, 25} {
			values = append(values, Datum{Kind: KindNumeric, Int: m, Scale: scale})
		}
	}
	for _, d := range values {
		if got, want := string(d.AppendValueText([]byte("a"))), "a"+d.Format(); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
