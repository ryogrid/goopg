package executor

import (
	"math/big"
	"math/rand"
	"testing"
	"time"
)

// TestAppendGroupKeyMatchesSetGroupKey pins the allocation-free group key
// (M0122-0012) to the string path it replaced in the hashed grouping loop:
// datumKey per column, with bpchar padding stripped by trimStringDatum where
// gkForms says so, joined by setGroupKey. The bytes must be identical: they
// are the group map's keys and the emission order's sort keys.
func TestAppendGroupKeyMatchesSetGroupKey(t *testing.T) {
	rng := rand.New(rand.NewSource(122012))
	bigM, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	pick := func() Datum {
		switch rng.Intn(11) {
		case 0:
			return NullDatum
		case 1:
			return NewBoolDatum(rng.Intn(2) == 0)
		case 2:
			return NewIntDatum(int64(rng.Intn(2000) - 1000))
		case 3:
			return Datum{Kind: KindNumeric, Int: int64(rng.Intn(100000) - 50000), Scale: int16(rng.Intn(4))}
		case 4:
			return newNumeric(bigM, rng.Intn(3))
		case 5:
			return NewStringDatum("A")
		case 6:
			return NewStringDatum("ab  ") // bpchar padding
		case 7:
			return NewStringDatum("")
		case 8:
			return NewBytesDatum([]byte{1, 2, byte(rng.Intn(256))})
		case 9:
			return NewTimeDatum(time.Unix(int64(rng.Intn(1e9)), 0).UTC())
		default:
			return NewIntervalDatumFull(int32(rng.Intn(24)), int32(rng.Intn(30)), int64(rng.Intn(1e6)))
		}
	}
	sets := [][]int{nil, {0}, {1}, {0, 1}, {2, 0}, {0, 1, 2, 3}}
	for trial := 0; trial < 3000; trial++ {
		o := &aggregateOp{gkForms: keyForms{{trim: rng.Intn(2) == 0}, {trim: rng.Intn(2) == 0}, {}, {trim: true}}}
		vals := Row{pick(), pick(), pick(), pick()}
		keys := make([]string, len(vals))
		for i, v := range vals {
			if o.gkForms[i].trim {
				v = trimStringDatum(v)
			}
			keys[i] = datumKey(v)
		}
		for si, set := range sets {
			for _, multi := range []bool{false, true} {
				want := o.setGroupKey(si, set, keys, multi)
				got := string(o.appendGroupKey(nil, si, set, vals, multi))
				if got != want {
					t.Fatalf("set %v multi=%v vals %v: appendGroupKey %q, setGroupKey %q", set, multi, vals, got, want)
				}
			}
		}
		for _, v := range vals {
			if got, want := string(appendDatumKey([]byte("pre"), v)), "pre"+datumKey(v); got != want {
				t.Fatalf("appendDatumKey(%v) = %q, want %q", v, got, want)
			}
		}
	}
}

// TestSameSortedGroupMatchesSameGroupKey pins M0122-0012 slice 58: the sorted
// Group compares a row's grouping values with the current group's stored
// parts through appendGroupColKey and a reused buffer (sameSortedGroup),
// instead of building evalGroupExprs' per-column datumKey strings for every
// row. Each column's key must be exactly the part evalGroupExprs built
// (datumKey, after trimStringDatum where gkForms is set), and the group
// decision must be sameGroupKey's, over the value kinds a group key takes —
// NULL, bool, int, numeric, big numeric, padded and empty strings, bytes,
// time, interval — with close pairs (equal after trimming, different kinds)
// so both answers occur.
func TestSameSortedGroupMatchesSameGroupKey(t *testing.T) {
	rng := rand.New(rand.NewSource(58))
	bigM, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	pick := func() Datum {
		switch rng.Intn(10) {
		case 0:
			return NullDatum
		case 1:
			return NewBoolDatum(rng.Intn(2) == 0)
		case 2:
			return NewIntDatum(int64(rng.Intn(3)))
		case 3:
			return Datum{Kind: KindNumeric, Int: int64(rng.Intn(3)), Scale: int16(rng.Intn(2))}
		case 4:
			return newNumeric(bigM, rng.Intn(2))
		case 5:
			return NewStringDatum([]string{"ab", "ab  ", "", " "}[rng.Intn(4)])
		case 6:
			return NewBytesDatum([]byte{byte(rng.Intn(2))})
		case 7:
			return NewTimeDatum(time.Unix(int64(rng.Intn(2)), 0).UTC())
		case 8:
			return NewIntervalDatumFull(int32(rng.Intn(2)), 0, 0)
		default:
			return NewStringDatum("2")
		}
	}
	parts := func(o *aggregateOp, vals Row) []string {
		keys := make([]string, len(vals))
		for i, v := range vals {
			if o.gkForms[i].trim {
				v = trimStringDatum(v)
			}
			keys[i] = datumKey(v)
		}
		return keys
	}
	same, differ := 0, 0
	for trial := 0; trial < 5000; trial++ {
		o := &aggregateOp{gkForms: keyForms{{trim: rng.Intn(2) == 0}, {trim: rng.Intn(2) == 0}, {trim: true}}}
		cur, row := Row{pick(), pick(), pick()}, Row{pick(), pick(), pick()}
		if rng.Intn(3) == 0 {
			copy(row, cur)
		}
		curParts, rowParts := parts(o, cur), parts(o, row)
		for i, v := range row {
			if got := string(o.appendGroupColKey(nil, i, v)); got != rowParts[i] {
				t.Fatalf("column %d value %v trim=%v: appendGroupColKey %q, evalGroupExprs part %q", i, v, o.gkForms[i], got, rowParts[i])
			}
		}
		// The group's parts as nextSorted keeps them: one buffer, per-column
		// end offsets (slice 87).
		o.sCurKey, o.sCurEnds = nil, nil
		for _, p := range curParts {
			o.sCurKey = append(o.sCurKey, p...)
			o.sCurEnds = append(o.sCurEnds, len(o.sCurKey))
		}
		want := sameGroupKey(curParts, rowParts)
		if got := o.sameSortedGroup(row); got != want {
			t.Fatalf("cur %v row %v trims %v: sameSortedGroup %v, sameGroupKey %v", cur, row, o.gkForms, got, want)
		}
		if want {
			same++
		} else {
			differ++
		}
	}
	if same < 500 || differ < 500 {
		t.Fatalf("fixture too one-sided: %d same, %d different", same, differ)
	}
}
