package executor

import (
	"math/big"
	"math/rand"
	"testing"
	"time"
)

// Two rows have the same key only if their columns are equal: no text of one
// column runs into the next, and a text is not a number.
func rowKeyTestValues() []Datum {
	big1, _ := new(big.Int).SetString("-123456789012345678901230", 10)
	ts := time.Date(2001, 2, 3, 4, 5, 6, 700000000, time.UTC)
	return []Datum{
		NullDatum, NewBoolDatum(true), NewBoolDatum(false),
		NewIntDatum(0), NewIntDatum(-42), NewIntDatum(1 << 62),
		{Kind: KindNumeric, Int: -1, Scale: 3}, {Kind: KindNumeric, Int: 1500, Scale: 3},
		{Kind: KindNumeric, Int: -1000, Scale: 3}, {Kind: KindNumeric, Int: 12, Scale: 0},
		NewNumericBigDatum(big1, 4),
		NewStringDatum(""), NewStringDatum("abc"), NewStringDatum("a.10"), NewStringDatum("0."), NewStringDatum("-."),
		NewStringDatum("x  "), NewStringDatum("..."), NewStringDatum("a|b"),
		NewBytesDatum([]byte{0, 'z', '.'}), NewBytesDatum(nil),
		NewTimestampTZDatum(ts), NewIntervalDatum(14, 3),
		testEnumDatum(1.5, "lbl.0"),
	}
}

func TestAppendRowKeyTrimmedDistinguishesRows(t *testing.T) {
	vals := append(rowKeyTestValues(),
		NewStringDatum("a.1"), NewStringDatum("a"), NewStringDatum("b"), NewStringDatum("<NULL>"), NewStringDatum("n"), NewStringDatum("b|abc"),
		NewBytesDatum([]byte{0}), NewBytesDatum([]byte("\x00x:0:")))
	seen := map[string][2]int{}
	for i := range vals {
		for j := range vals {
			key := rowKeyTrimmed(nil, Row{vals[i], vals[j]}, nil, nil)
			if old, dup := seen[key]; dup {
				t.Errorf("(%v, %v) and (%v, %v) have the key %q", vals[old[0]], vals[old[1]], vals[i], vals[j], key)
			}
			seen[key] = [2]int{i, j}
			if got := string(appendRowKeyTrimmed(nil, []byte("prefix"), Row{vals[i], vals[j]}, nil, nil)); got != "prefix"+key {
				t.Fatalf("appended to a prefix: %q, want %q", got, "prefix"+key)
			}
		}
	}
	equal := [][2]Datum{
		{NewIntDatum(0), {Kind: KindNumeric, Int: 0, Scale: 2}},
		{NewIntDatum(12), {Kind: KindNumeric, Int: 1200, Scale: 2}},
		{NewStringDatum("x"), NewStringDatum("x  ")},
	}
	for _, e := range equal {
		if a, b := rowKeyTrimmed(nil, Row{e[0]}, nil, keyForms{{trim: true}}), rowKeyTrimmed(nil, Row{e[1]}, nil, keyForms{{trim: true}}); a != b {
			t.Errorf("%v and %v have the keys %q and %q", e[0], e[1], a, b)
		}
	}
	row := Row{NewIntDatum(1), NewIntDatum(2)}
	if rowKeyTrimmed(nil, row, map[int]bool{0: true}, nil) != rowKeyTrimmed(nil, row[1:], nil, nil) {
		t.Error("a column that is left out is in the key")
	}
}

func TestAppendFormatNumericMatchesFormatNumeric(t *testing.T) {
	r := rand.New(rand.NewSource(7070))
	mants := []int64{0, 1, -1, 9, -10, 100, 123456789, -987654321, 1<<63 - 1, -1 << 63, -(1<<63 - 1)}
	for range 50000 {
		m := r.Int63() >> uint(r.Intn(63))
		if r.Intn(2) == 0 {
			m = -m
		}
		mants = append(mants, m)
	}
	for _, m := range mants {
		for _, sc := range []int16{0, 1, 2, 3, 5, 16, 19, 20, 25} {
			want := formatNumeric(m, sc)
			if got := string(appendFormatNumeric([]byte("p"), m, sc)); got != "p"+want {
				t.Fatalf("appendFormatNumeric(%d, %d) = %q, want %q", m, sc, got[1:], want)
			}
		}
	}
}
