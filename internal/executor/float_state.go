package executor

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// The transition and combine functions of the aggregates over float8 (float.c), for an
// aggregate of a user. The states are {N, Sx, Sxx} and {N, Sx, Sxx, Sy, Syy, Sxy}.
var floatStateProcs = map[uint32]builtinProc{
	222:  floatState("float8_accum", 3, 1, accumFloat),
	276:  floatState("float8_combine", 3, 2, combineFloats),
	2806: floatState("float8_regr_accum", 6, 1, accumPair),
	3342: floatState("float8_regr_combine", 6, 2, combinePairs),
}

// floatState wraps f, whose first arguments are states; the others follow them in in.
func floatState(name string, size, states int, f func(m *geoMath, s, in []float64) []float64) builtinProc {
	return builtinProc{fn: func(args []Datum) (Datum, error) {
		var in []float64
		for i, a := range args {
			if i >= states {
				v, _ := datumAsFloat64(a)
				in = append(in, v)
				continue
			}
			elems := parseTextArray(a.StringValue())
			if len(elems) != size || strings.HasPrefix(a.StringValue(), "{{") {
				return NullDatum, &ExecError{Code: "XX000", Message: fmt.Sprintf("%s: expected %d-element float8 array", name, size)}
			}
			for _, e := range elems {
				v, err := strconv.ParseFloat(e, 64)
				if err != nil && !math.IsInf(v, 0) { // NULL
					return NullDatum, &ExecError{Code: "XX000", Message: fmt.Sprintf("%s: expected %d-element float8 array", name, size)}
				}
				in = append(in, v)
			}
		}
		var m geoMath
		out := make([]string, size)
		for i, v := range f(&m, in[:size], in[size:]) {
			out[i] = PGFloatOut(v, 64)
		}
		return NewStringDatum("{" + strings.Join(out, ",") + "}"), m.err
	}}
}

func (m *geoMath) overflow() {
	if m.err == nil {
		m.err = &ExecError{Code: "22003", Message: "value out of range: overflow"}
	}
}

func isInf(vs ...float64) bool {
	for _, v := range vs {
		if math.IsInf(v, 0) {
			return true
		}
	}
	return false
}

func infAsNaN(v float64) float64 {
	if math.IsInf(v, 0) {
		return math.NaN()
	}
	return v
}

func accumFloat(m *geoMath, s, in []float64) []float64 {
	x, n, sx, sxx := in[0], s[0]+1, s[1]+in[0], s[2]
	if s[0] > 0 {
		tmp := float64(x*n) - sx
		sxx += float64(tmp*tmp) / float64(n*s[0])
		if isInf(sx, sxx) {
			if !isInf(s[1], x) {
				m.overflow()
			}
			sxx = math.NaN()
		}
	} else if isInf(x) || math.IsNaN(x) {
		sxx = math.NaN()
	}
	return []float64{n, sx, sxx}
}

func combineFloats(m *geoMath, a, b []float64) []float64 {
	if a[0] == 0 {
		return b
	}
	if b[0] == 0 {
		return a
	}
	n, sx := a[0]+b[0], m.add(a[1], b[1])
	tmp := a[1]/a[0] - b[1]/b[0]
	return []float64{n, sx, m.addSquares(a[2], b[2], float64(float64(float64(a[0]*b[0])*tmp)*tmp)/n)}
}

func (m *geoMath) addSquares(a, b, between float64) float64 {
	s := a + b + between
	if isInf(s) && !isInf(a, b) {
		m.overflow()
	}
	return s
}

func accumPair(m *geoMath, s, in []float64) []float64 {
	y, x := in[0], in[1]
	n, sx, sxx, sy, syy, sxy := s[0]+1, s[1]+x, s[2], s[3]+y, s[4], s[5]
	if s[0] > 0 {
		dx, dy, scale := float64(x*n)-sx, float64(y*n)-sy, 1/float64(n*s[0])
		sxx += float64(float64(dx*dx) * scale)
		syy += float64(float64(dy*dy) * scale)
		sxy += float64(float64(dx*dy) * scale)
		if isInf(sx, sxx) && !isInf(s[1], x) || isInf(sy, syy) && !isInf(s[3], y) || isInf(sxy) && !isInf(s[1], x, s[3], y) {
			m.overflow()
		}
		sxx, syy, sxy = infAsNaN(sxx), infAsNaN(syy), infAsNaN(sxy)
	} else {
		if isInf(x) || math.IsNaN(x) {
			sxx, sxy = math.NaN(), math.NaN()
		}
		if isInf(y) || math.IsNaN(y) {
			syy, sxy = math.NaN(), math.NaN()
		}
	}
	return []float64{n, sx, sxx, sy, syy, sxy}
}

func combinePairs(m *geoMath, a, b []float64) []float64 {
	if a[0] == 0 {
		return b
	}
	if b[0] == 0 {
		return a
	}
	n, both := a[0]+b[0], float64(a[0]*b[0])
	dx, dy := a[1]/a[0]-b[1]/b[0], a[3]/a[0]-b[3]/b[0]
	sx := m.add(a[1], b[1])
	sxx := m.addSquares(a[2], b[2], float64(float64(both*dx)*dx)/n)
	sy := m.add(a[3], b[3])
	syy := m.addSquares(a[4], b[4], float64(float64(both*dy)*dy)/n)
	return []float64{n, sx, sxx, sy, syy, m.addSquares(a[5], b[5], float64(float64(both*dx)*dy)/n)}
}
