package executor

import (
	"math"
	"slices"
)

// The functions of geo_ops.c that compare two geometric values, measure one or combine
// two paths or boxes. geo_closest.go has
// those that search intersections and closest points.

func fpLt(a, b float64) bool { return a+geoEpsilon < b }
func fpLe(a, b float64) bool { return a <= b+geoEpsilon }
func fpGt(a, b float64) bool { return a > b+geoEpsilon }
func fpGe(a, b float64) bool { return a+geoEpsilon >= b }
func fpNe(a, b float64) bool { return a != b && math.Abs(a-b) > geoEpsilon }

type geoBox struct{ high, low [2]float64 }

type geoCircle struct {
	center [2]float64
	radius float64
}

func (c geoCircle) low(m *geoMath, axis int) float64  { return m.sub(c.center[axis], c.radius) }
func (c geoCircle) high(m *geoMath, axis int) float64 { return m.add(c.center[axis], c.radius) }

type geoLseg [2][2]float64

type geoPath struct {
	points [][2]float64
	closed bool
}

func boxArg(text string) (geoBox, error) {
	hx, hy, lx, ly, ok := parseBoxLiteral(text)
	if !ok {
		return geoBox{}, badGeoText("box", text)
	}
	return geoBox{[2]float64{hx, hy}, [2]float64{lx, ly}}, nil
}

func circleArg(text string) (geoCircle, error) {
	x, y, r, ok := parseCircleLiteral(text)
	if !ok {
		return geoCircle{}, badGeoText("circle", text)
	}
	return geoCircle{[2]float64{x, y}, r}, nil
}

func lsegArg(text string) (s geoLseg, err error) {
	x1, y1, x2, y2, bad := parseLsegLiteral(text)
	if bad != nil {
		return s, bad
	}
	return geoLseg{{x1, y1}, {x2, y2}}, nil
}

func pathArg(text string) (p geoPath, err error) {
	points, closed, bad := parsePathLiteral(text)
	if bad != nil {
		return p, bad
	}
	return geoPath{points, closed}, nil
}

func polygonArg(text string) (p [][2]float64, err error) {
	points, bad := parsePolygonLiteral(text)
	if bad != nil {
		return nil, bad
	}
	return points, nil
}

func lineArg(text string) (l [3]float64, err error) {
	a, b, c, bad := parseLineLiteral(text)
	if bad != nil {
		return l, bad
	}
	return [3]float64{a, b, c}, nil
}

func geoUnary[A, R any](arg func(string) (A, error), f func(*geoMath, A) R, out func(R) Datum) builtinProc {
	return builtinProc{fn: func(args []Datum) (Datum, error) {
		a, err := arg(args[0].StringValue())
		if err != nil {
			return NullDatum, err
		}
		var m geoMath
		r := f(&m, a)
		return out(r), m.err
	}}
}

func geoBinary[A, B, R any](argA func(string) (A, error), argB func(string) (B, error), f func(*geoMath, A, B) R, out func(R) Datum) builtinProc {
	return builtinProc{fn: func(args []Datum) (Datum, error) {
		a, err := argA(args[0].StringValue())
		if err != nil {
			return NullDatum, err
		}
		b, err := argB(args[1].StringValue())
		if err != nil {
			return NullDatum, err
		}
		var m geoMath
		r := f(&m, a, b)
		return out(r), m.err
	}}
}

func geoFloat(f float64) Datum    { return floatTextDatum(PGFloatOut(f, 64)) }
func geoPoint(p [2]float64) Datum { return NewStringDatum(pointCanonicalText(p[0], p[1])) }
func geoInt(n int) Datum          { return NewIntDatum(int64(n)) }

func (m *geoMath) distance(a, b [2]float64) float64 {
	return m.hypot(m.sub(a[0], b[0]), m.sub(a[1], b[1]))
}

func (m *geoMath) middle(a, b [2]float64) [2]float64 {
	return [2]float64{m.div(m.add(a[0], b[0]), 2), m.div(m.add(a[1], b[1]), 2)}
}

func boxArea(m *geoMath, b geoBox) float64 {
	return m.mul(m.sub(b.high[0], b.low[0]), m.sub(b.high[1], b.low[1]))
}

func boxCenter(m *geoMath, b geoBox) [2]float64 { return m.middle(b.high, b.low) }

func circleArea(m *geoMath, c geoCircle) float64 { return m.mul(m.mul(c.radius, c.radius), math.Pi) }

func lsegLength(m *geoMath, s geoLseg) float64 { return m.distance(s[0], s[1]) }

func pathLength(m *geoMath, p geoPath) (sum float64) {
	for i := range p.points {
		if i > 0 {
			sum = m.add(sum, m.distance(p.points[i-1], p.points[i]))
		} else if p.closed {
			sum = m.add(sum, m.distance(p.points[len(p.points)-1], p.points[0]))
		}
	}
	return sum
}

func circleToPoint(m *geoMath, c geoCircle, p [2]float64) float64 {
	if d := m.sub(m.distance(p, c.center), c.radius); !(d < 0) {
		return d
	}
	return 0
}

func sameLseg(_ *geoMath, a, b geoLseg) bool { return samePoint(a[0], b[0]) && samePoint(a[1], b[1]) }

// samePolygon is poly_same: the points may start elsewhere and run the other way.
func samePolygon(_ *geoMath, a, b [][2]float64) bool {
	n := len(a)
	if n != len(b) {
		return false
	}
	for start := range b {
		for _, step := range []int{1, n - 1} {
			if matchesFrom(a, b, start, step) {
				return true
			}
		}
	}
	return false
}

func matchesFrom(a, b [][2]float64, start, step int) bool {
	for i := range a {
		if !samePoint(b[(start+i*step)%len(b)], a[i]) {
			return false
		}
	}
	return true
}

func equalLines(m *geoMath, a, b [3]float64) bool {
	if slices.ContainsFunc(append(a[:], b[:]...), math.IsNaN) {
		for i := range a {
			if a[i] != b[i] && !(math.IsNaN(a[i]) && math.IsNaN(b[i])) {
				return false
			}
		}
		return true
	}
	ratio := 1.0
	for i := range b {
		if math.Abs(b[i]) > geoEpsilon {
			ratio = m.div(a[i], b[i])
			break
		}
	}
	return geoEqual(a[0], m.mul(ratio, b[0])) && geoEqual(a[1], m.mul(ratio, b[1])) && geoEqual(a[2], m.mul(ratio, b[2]))
}

func pathAdd(args []Datum) (Datum, error) {
	a, err := pathArg(args[0].StringValue())
	if err != nil {
		return NullDatum, err
	}
	b, err := pathArg(args[1].StringValue())
	if err != nil || a.closed || b.closed {
		return NullDatum, err
	}
	return NewStringDatum(pathCanonicalText(append(a.points, b.points...), false)), nil
}

func boxIntersect(args []Datum) (Datum, error) {
	a, err := boxArg(args[0].StringValue())
	if err != nil {
		return NullDatum, err
	}
	b, err := boxArg(args[1].StringValue())
	if err != nil {
		return NullDatum, err
	}
	// float8_min and float8_max: NaN is the largest value.
	less := func(x, y float64) bool { return x < y || !math.IsNaN(x) && math.IsNaN(y) }
	for i := range a.high {
		if !fpLe(a.low[i], b.high[i]) || !fpLe(b.low[i], a.high[i]) {
			return NullDatum, nil
		}
	}
	for i := range a.high {
		if less(b.high[i], a.high[i]) {
			a.high[i] = b.high[i]
		}
		if less(a.low[i], b.low[i]) {
			a.low[i] = b.low[i]
		}
	}
	return NewStringDatum(boxCanonicalText(a.high[0], a.high[1], a.low[0], a.low[1])), nil
}

var geoProcs = map[uint32]builtinProc{
	138:  geoUnary(boxArg, boxCenter, geoPoint),
	980:  {fn: boxIntersect},
	978:  geoBinary(boxArg, boxArg, func(m *geoMath, a, b geoBox) float64 { return m.distance(boxCenter(m, a), boxCenter(m, b)) }, geoFloat),
	1435: {fn: pathAdd},
	1432: geoUnary(pathArg, func(_ *geoMath, p geoPath) int { return len(p.points) }, geoInt),
	987:  geoUnary(pathArg, pathLength, geoFloat),
	225:  geoUnary(lsegArg, func(m *geoMath, s geoLseg) [2]float64 { return m.middle(s[0], s[1]) }, geoPoint),
	1487: geoUnary(lsegArg, lsegLength, geoFloat),
	997:  geoUnary(lsegArg, func(_ *geoMath, s geoLseg) bool { return geoEqual(s[0][0], s[1][0]) }, NewBoolDatum), // lseg_vertical
	998:  geoUnary(lsegArg, func(_ *geoMath, s geoLseg) bool { return geoEqual(s[0][1], s[1][1]) }, NewBoolDatum),
	1498: geoUnary(lineArg, func(_ *geoMath, l [3]float64) bool { return math.Abs(l[1]) <= geoEpsilon }, NewBoolDatum), // line_vertical
	1499: geoUnary(lineArg, func(_ *geoMath, l [3]float64) bool { return math.Abs(l[0]) <= geoEpsilon }, NewBoolDatum),
	1492: geoBinary(lineArg, lineArg, equalLines, NewBoolDatum),
	1445: geoUnary(polygonArg, func(_ *geoMath, p [][2]float64) int { return len(p) }, geoInt),
	339:  geoBinary(polygonArg, polygonArg, samePolygon, NewBoolDatum),
	1472: geoUnary(circleArg, func(_ *geoMath, c geoCircle) [2]float64 { return c.center }, geoPoint),
	3290: geoBinary(circleArg, pointArg, circleToPoint, geoFloat),
	1476: geoBinary(pointArg, circleArg, func(m *geoMath, p [2]float64, c geoCircle) float64 { return circleToPoint(m, c, p) }, geoFloat),
	1477: geoBinary(circleArg, pointArg, func(m *geoMath, c geoCircle, p [2]float64) bool { return m.distance(c.center, p) <= c.radius }, NewBoolDatum),
	1478: geoBinary(pointArg, circleArg, func(m *geoMath, p [2]float64, c geoCircle) bool { return m.distance(c.center, p) <= c.radius }, NewBoolDatum),
	1471: geoBinary(circleArg, circleArg, func(m *geoMath, a, b geoCircle) float64 {
		return max(m.sub(m.distance(a.center, b.center), m.add(a.radius, b.radius)), 0)
	}, geoFloat),

	186: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return samePoint(a.high, b.high) && samePoint(a.low, b.low) }),
	188: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpLt(a.high[0], b.low[0]) }), // box_left
	189: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpLe(a.high[0], b.high[0]) }),
	190: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpGe(a.low[0], b.low[0]) }),
	191: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpGt(a.low[0], b.high[0]) }),

	2562: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpLt(a.high[1], b.low[1]) }), // box_below
	2563: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpLe(a.high[1], b.high[1]) }),
	2564: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpGe(a.low[1], b.low[1]) }),
	2565: compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpGt(a.low[1], b.high[1]) }),
	115:  compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpGe(a.low[1], b.high[1]) }), // box_above_eq
	116:  compareGeo(boxArg, func(_ *geoMath, a, b geoBox) bool { return fpLe(a.high[1], b.low[1]) }),

	1452: compareGeo(circleArg, func(_ *geoMath, a, b geoCircle) bool { // circle_same
		return (math.IsNaN(a.radius) && math.IsNaN(b.radius) || geoEqual(a.radius, b.radius)) && samePoint(a.center, b.center)
	}),
	1453: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool {
		return fpLe(m.distance(a.center, b.center), m.sub(a.radius, b.radius))
	}),
	1458: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool {
		return fpLe(m.distance(a.center, b.center), m.sub(b.radius, a.radius))
	}),
	1459: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool {
		return fpLe(m.distance(a.center, b.center), m.add(a.radius, b.radius))
	}),
	1454: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool { return fpLt(a.high(m, 0), b.low(m, 0)) }), // circle_left
	1455: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool { return fpLe(a.high(m, 0), b.high(m, 0)) }),
	1456: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool { return fpGe(a.low(m, 0), b.low(m, 0)) }),
	1457: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool { return fpGt(a.low(m, 0), b.high(m, 0)) }),
	1460: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool { return fpLt(a.high(m, 1), b.low(m, 1)) }), // circle_below
	1461: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool { return fpGt(a.low(m, 1), b.high(m, 1)) }),
	2587: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool { return fpLe(a.high(m, 1), b.high(m, 1)) }),
	2588: compareGeo(circleArg, func(m *geoMath, a, b geoCircle) bool { return fpGe(a.low(m, 1), b.low(m, 1)) }),

	999:  compareGeo(lsegArg, sameLseg),
	1482: compareGeo(lsegArg, func(m *geoMath, a, b geoLseg) bool { return !sameLseg(m, a, b) }),
	1483: compareSizes(lsegArg, lsegLength, fpLt),
	1484: compareSizes(lsegArg, lsegLength, fpLe),
	1485: compareSizes(lsegArg, lsegLength, fpGt),
	1486: compareSizes(lsegArg, lsegLength, fpGe),

	126: compareSizes(boxArg, boxArea, fpGe),
	127: compareSizes(boxArg, boxArea, fpGt),
	128: compareSizes(boxArg, boxArea, geoEqual),
	129: compareSizes(boxArg, boxArea, fpLt),
	130: compareSizes(boxArg, boxArea, fpLe),

	1462: compareSizes(circleArg, circleArea, geoEqual),
	1463: compareSizes(circleArg, circleArea, fpNe),
	1464: compareSizes(circleArg, circleArea, fpLt),
	1465: compareSizes(circleArg, circleArea, fpGt),
	1466: compareSizes(circleArg, circleArea, fpLe),
	1467: compareSizes(circleArg, circleArea, fpGe),

	982: compareGeo(pathArg, func(_ *geoMath, a, b geoPath) bool { return len(a.points) < len(b.points) }),
	983: compareGeo(pathArg, func(_ *geoMath, a, b geoPath) bool { return len(a.points) > len(b.points) }),
	984: compareGeo(pathArg, func(_ *geoMath, a, b geoPath) bool { return len(a.points) == len(b.points) }),
	985: compareGeo(pathArg, func(_ *geoMath, a, b geoPath) bool { return len(a.points) <= len(b.points) }),
	986: compareGeo(pathArg, func(_ *geoMath, a, b geoPath) bool { return len(a.points) >= len(b.points) }),
}

func compareGeo[A any](arg func(string) (A, error), f func(m *geoMath, a, b A) bool) builtinProc {
	return geoBinary(arg, arg, f, NewBoolDatum)
}

func compareSizes[A any](arg func(string) (A, error), size func(*geoMath, A) float64, f func(a, b float64) bool) builtinProc {
	return compareGeo(arg, func(m *geoMath, a, b A) bool { return f(size(m, a), size(m, b)) })
}
