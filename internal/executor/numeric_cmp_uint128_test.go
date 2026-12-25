package executor

import (
	"math"
	"math/big"
	"math/rand"
	"testing"
)

// TestNumericCmpUint128MatchesBig compares numericCmpUint128 with the comparison of
// big integers, for mantissas in the Datum and outside of it.
func TestNumericCmpUint128MatchesBig(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	pick := func() Datum {
		var m *big.Int
		switch rng.Intn(5) {
		case 0:
			m = big.NewInt(int64(rng.Intn(3) - 1))
		case 1:
			m = new(big.Int).SetUint64(math.MaxUint64 - uint64(rng.Intn(3)))
		case 2:
			m = new(big.Int).Mul(big.NewInt(int64(rng.Intn(20))), pow10Big(rng.Intn(36)))
		case 3:
			m = new(big.Int).SetUint64(rng.Uint64())
		default:
			m = new(big.Int).Mul(new(big.Int).SetUint64(rng.Uint64()), new(big.Int).SetUint64(rng.Uint64()>>rng.Intn(64)))
		}
		if rng.Intn(2) == 0 {
			m.Neg(m)
		}
		return newNumeric(m, rng.Intn(46))
	}
	known, equal := 0, 0
	for range 200000 {
		a, b := pick(), pick()
		if rng.Intn(4) == 0 && a.Scale < 40 { // the same value with more decimals
			up := rng.Intn(4) * rng.Intn(9)
			b = newNumeric(new(big.Int).Mul(numericMant(a), pow10Big(up)), int(a.Scale)+up)
		}
		am, bm, _ := alignNumericBig(numericMant(a), a.Scale, numericMant(b), b.Scale)
		want := am.Cmp(bm)
		got, ok := numericCmpUint128(a, b)
		if ok {
			known++
			if got != want {
				t.Fatalf("%v and %v: got %d, want %d", a, b, got, want)
			}
			if want == 0 {
				equal++
			}
		}
	}
	if known < 150000 || equal < 10000 {
		t.Fatalf("only %d answers, %d of them equal", known, equal)
	}
}
