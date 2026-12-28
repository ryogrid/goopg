package executor

import "math"

// The functions of geo_ops.c that search intersections and closest points.

type geoPt = [2]float64

func fpZero(a float64) bool { return math.Abs(a) <= geoEpsilon }

// float8Less is float8_lt: NaN is the largest value.
func float8Less(a, b float64) bool { return !math.IsNaN(a) && (math.IsNaN(b) || a < b) }

func float8Min(a, b float64) float64 {
	if float8Less(a, b) {
		return a
	}
	return b
}

func float8Max(a, b float64) float64 {
	if float8Less(b, a) {
		return a
	}
	return b
}

// slope is point_sl.
func (m *geoMath) slope(a, b geoPt) float64 {
	switch {
	case geoEqual(a[0], b[0]):
		return math.Inf(1)
	case geoEqual(a[1], b[1]):
		return 0
	}
	return m.div(m.sub(a[1], b[1]), m.sub(a[0], b[0]))
}

// inverseSlope is point_invsl.
func (m *geoMath) inverseSlope(a, b geoPt) float64 {
	switch {
	case geoEqual(a[0], b[0]):
		return 0
	case geoEqual(a[1], b[1]):
		return math.Inf(1)
	}
	return m.div(m.sub(a[0], b[0]), m.sub(b[1], a[1]))
}

func (m *geoMath) lineSlope(l [3]float64) float64 {
	switch {
	case fpZero(l[0]):
		return 0
	case fpZero(l[1]):
		return math.Inf(1)
	}
	return m.div(l[0], -l[1])
}

func (m *geoMath) lineInverseSlope(l [3]float64) float64 {
	switch {
	case fpZero(l[0]):
		return math.Inf(1)
	case fpZero(l[1]):
		return 0
	}
	return m.div(l[1], l[0])
}

// noMinusZero is what the C functions do after a computation that can give -0.
func noMinusZero(f float64) float64 {
	if f == 0 {
		return 0
	}
	return f
}

// lineThrough is line_construct.
func (m *geoMath) lineThrough(p geoPt, slope float64) [3]float64 {
	switch {
	case math.IsInf(slope, 0):
		return [3]float64{-1, 0, p[0]}
	case slope == 0:
		return [3]float64{0, -1, p[1]}
	}
	return [3]float64{slope, -1, noMinusZero(m.sub(p[1], m.mul(slope, p[0])))}
}

// crossLines is line_interpt_line.
func (m *geoMath) crossLines(a, b [3]float64) (p geoPt, ok bool) {
	if fpZero(a[1]) {
		if a, b = b, a; fpZero(a[1]) {
			return p, false
		}
	}
	if geoEqual(b[0], m.mul(a[0], m.div(b[1], a[1]))) {
		return p, false
	}
	x := m.div(m.sub(m.mul(a[1], b[2]), m.mul(b[1], a[2])), m.sub(m.mul(a[0], b[1]), m.mul(b[0], a[1])))
	y := m.div(-m.add(m.mul(a[0], x), a[2]), a[1])
	return geoPt{noMinusZero(x), noMinusZero(y)}, true
}

func (m *geoMath) onLine(l [3]float64, p geoPt) bool {
	return fpZero(m.add(m.add(m.mul(l[0], p[0]), m.mul(l[1], p[1])), l[2]))
}

func (m *geoMath) onLseg(s geoLseg, p geoPt) bool {
	return geoEqual(m.distance(p, s[0])+m.distance(p, s[1]), m.distance(s[0], s[1]))
}

// lsegCrossesLine is lseg_interpt_line. It gives an end of the segment as it is.
func (m *geoMath) lsegCrossesLine(s geoLseg, l [3]float64) (geoPt, bool) {
	p, ok := m.crossLines(m.lineThrough(s[0], m.slope(s[0], s[1])), l)
	if !ok || !m.onLseg(s, p) {
		return geoPt{}, false
	}
	for _, end := range s {
		if samePoint(end, p) {
			return end, true
		}
	}
	return p, true
}

// crossLsegs is lseg_interpt_lseg.
func (m *geoMath) crossLsegs(a, b geoLseg) (geoPt, bool) {
	p, ok := m.lsegCrossesLine(a, m.lineThrough(b[0], m.slope(b[0], b[1])))
	if !ok || !m.onLseg(b, p) {
		return geoPt{}, false
	}
	return p, true
}

// The functions closest... give a point of the first argument, and its distance to the
// second one.

func (m *geoMath) closestOnLine(l [3]float64, p geoPt) (geoPt, float64) {
	c, ok := m.crossLines(m.lineThrough(p, m.lineInverseSlope(l)), l)
	if !ok {
		return p, math.NaN()
	}
	return c, m.distance(c, p)
}

func (m *geoMath) closestToLine(s geoLseg, l [3]float64) (geoPt, float64) {
	if p, ok := m.lsegCrossesLine(s, l); ok {
		return p, 0
	}
	_, d0 := m.closestOnLine(l, s[0])
	_, d1 := m.closestOnLine(l, s[1])
	if d0 < d1 {
		return s[0], d0
	}
	return s[1], d1
}

func (m *geoMath) closestOnLseg(s geoLseg, p geoPt) (geoPt, float64) {
	c, _ := m.closestToLine(s, m.lineThrough(p, m.inverseSlope(s[0], s[1])))
	return c, m.distance(c, p)
}

func (m *geoMath) closestLsegs(on, to geoLseg) (geoPt, float64) {
	if p, ok := m.crossLsegs(on, to); ok {
		return p, 0
	}
	p, dist := m.closestOnLseg(on, to[0])
	if q, d := m.closestOnLseg(on, to[1]); float8Less(d, dist) {
		p, dist = q, d
	}
	for _, end := range on {
		if _, d := m.closestOnLseg(to, end); float8Less(d, dist) {
			p, dist = end, d
		}
	}
	return p, dist
}

// sides are the four sides of a box, in the order of the C functions.
func (b geoBox) sides() [4]geoLseg {
	p, q := geoPt{b.low[0], b.high[1]}, geoPt{b.high[0], b.low[1]}
	return [4]geoLseg{{b.low, p}, {b.high, p}, {b.low, q}, {b.high, q}}
}

func (b geoBox) contains(p geoPt) bool {
	return b.high[0] >= p[0] && b.low[0] <= p[0] && b.high[1] >= p[1] && b.low[1] <= p[1]
}

func (b geoBox) containsBox(c geoBox) bool {
	return fpGe(b.high[0], c.high[0]) && fpLe(b.low[0], c.low[0]) && fpGe(b.high[1], c.high[1]) && fpLe(b.low[1], c.low[1])
}

func (b geoBox) overlaps(c geoBox) bool {
	return fpLe(b.low[0], c.high[0]) && fpLe(c.low[0], b.high[0]) && fpLe(b.low[1], c.high[1]) && fpLe(c.low[1], b.high[1])
}

func boundBox(points []geoPt) geoBox {
	b := geoBox{points[0], points[0]}
	for _, p := range points[1:] {
		for i := range p {
			b.low[i], b.high[i] = float8Min(p[i], b.low[i]), float8Max(p[i], b.high[i])
		}
	}
	return b
}

func (m *geoMath) closestOnBox(b geoBox, p geoPt) (c geoPt, dist float64) {
	if b.contains(p) {
		return p, 0
	}
	for i, side := range b.sides() {
		if q, d := m.closestOnLseg(side, p); i == 0 || float8Less(d, dist) {
			c, dist = q, d
		}
	}
	return c, dist
}

// boxCrossesLseg is box_interpt_lseg.
func (m *geoMath) boxCrossesLseg(b geoBox, s geoLseg) bool {
	if !boundBox(s[:]).overlaps(b) {
		return false
	}
	if b.contains(s[0]) || b.contains(s[1]) {
		return true
	}
	for _, side := range b.sides() {
		if _, ok := m.crossLsegs(side, s); ok {
			return true
		}
	}
	return false
}

func (m *geoMath) closestBoxLseg(b geoBox, s geoLseg) (c geoPt, dist float64) {
	if m.boxCrossesLseg(b, s) {
		c, _ = m.closestOnLseg(s, boxCenter(m, b))
		return c, 0
	}
	for i, side := range b.sides() {
		if q, d := m.closestLsegs(side, s); i == 0 || float8Less(d, dist) {
			c, dist = q, d
		}
	}
	return c, dist
}

func (m *geoMath) lineCrossesBox(l [3]float64, b geoBox) bool {
	for _, side := range b.sides() {
		if _, ok := m.lsegCrossesLine(side, l); ok {
			return true
		}
	}
	return false
}

// segments calls f for the segments of a path until it returns false. A polygon is a
// closed path.
func (p geoPath) segments(f func(geoLseg) bool) {
	for i, q := range p.points {
		prev := i - 1
		if i == 0 {
			if !p.closed {
				continue
			}
			prev = len(p.points) - 1
		}
		if !f(geoLseg{p.points[prev], q}) {
			return
		}
	}
}

// crossPaths tells whether a segment of a crosses one of b.
func (m *geoMath) crossPaths(a, b geoPath) (crossed bool) {
	a.segments(func(s geoLseg) bool {
		b.segments(func(t geoLseg) bool {
			_, crossed = m.crossLsegs(s, t)
			return !crossed
		})
		return !crossed
	})
	return crossed
}

// pathDistance is the smallest distance of two segments, or nil without any.
func (m *geoMath) pathDistance(a, b geoPath) (least *float64) {
	a.segments(func(s geoLseg) bool {
		b.segments(func(t geoLseg) bool {
			if _, d := m.closestLsegs(s, t); least == nil || float8Less(d, *least) {
				least = &d
			}
			return true
		})
		return true
	})
	return least
}

func (m *geoMath) pointPathDistance(p geoPt, path geoPath) float64 {
	least, any := 0.0, false
	path.segments(func(s geoLseg) bool {
		if _, d := m.closestOnLseg(s, p); !any || float8Less(d, least) {
			least, any = d, true
		}
		return true
	})
	return least
}

func (m *geoMath) pointPolygonDistance(p geoPt, poly []geoPt) float64 {
	if m.inside(p, poly) {
		return 0
	}
	_, least := m.closestOnLseg(geoLseg{poly[0], poly[len(poly)-1]}, p)
	for i := range poly[1:] {
		if _, d := m.closestOnLseg(geoLseg{poly[i], poly[i+1]}, p); float8Less(d, least) {
			least = d
		}
	}
	return least
}

func (m *geoMath) circlePolygonDistance(c geoCircle, poly []geoPt) float64 {
	d := m.sub(m.pointPolygonDistance(c.center, poly), c.radius)
	if d < 0 {
		return 0
	}
	return d
}

// inside is point_inside: the point is in the polygon or on its border.
func (m *geoMath) inside(p geoPt, poly []geoPt) bool {
	prev := m.subPoint(poly[len(poly)-1], p)
	total := 0
	for _, q := range poly {
		q = m.subPoint(q, p)
		cross, border := m.crossing(q, prev)
		if border {
			return true
		}
		total += cross
		prev = q
	}
	return total != 0
}

// crossing is lseg_crossing: how the segment from prev to p crosses the positive X axis,
// and whether it goes through the origin.
func (m *geoMath) crossing(p, prev geoPt) (cross int, border bool) {
	x, y := p[0], p[1]
	if fpZero(y) {
		switch {
		case fpZero(x):
			return 0, true
		case fpGt(x, 0):
			if fpZero(prev[1]) {
				return 0, !fpGt(prev[0], 0)
			}
			if fpLt(prev[1], 0) {
				return 1, false
			}
			return -1, false
		}
		return 0, fpZero(prev[1]) && !fpLt(prev[0], 0)
	}
	sign := -1
	if fpGt(y, 0) {
		sign = 1
	}
	switch {
	case fpZero(prev[1]):
		if fpLt(prev[0], 0) {
			return 0, false
		}
		return sign, false
	case sign < 0 && fpLt(prev[1], 0), sign > 0 && fpGt(prev[1], 0):
		return 0, false
	case fpGe(x, 0) && fpGt(prev[0], 0):
		return 2 * sign, false
	case fpLt(x, 0) && fpLe(prev[0], 0):
		return 0, false
	}
	z := m.sub(m.mul(m.sub(x, prev[0]), y), m.mul(m.sub(y, prev[1]), x))
	switch {
	case fpZero(z):
		return 0, true
	case sign < 0 && fpLt(z, 0), sign > 0 && fpGt(z, 0):
		return 0, false
	}
	return 2 * sign, false
}

// lsegInside is lseg_inside_poly for the sides of the polygon from the one that ends at
// the point start.
func (m *geoMath) lsegInside(a, b geoPt, poly []geoPt, start int) bool {
	t := geoLseg{a, b}
	in, crossed := true, false
	from := poly[(start+len(poly)-1)%len(poly)]
	for i := start; i < len(poly) && in; i++ {
		s := geoLseg{from, poly[i]}
		if m.onLseg(s, a) {
			if m.onLseg(s, b) {
				return true
			}
			in = m.touchedInside(a, b, s, poly, i+1)
		} else if m.onLseg(s, b) {
			in = m.touchedInside(b, a, s, poly, i+1)
		} else if p, ok := m.crossLsegs(t, s); ok {
			crossed = true
			in = m.lsegInside(a, p, poly, i+1) && m.lsegInside(b, p, poly, i+1)
		}
		from = s[1]
	}
	if in && !crossed {
		return m.inside(m.middle(a, b), poly)
	}
	return in
}

// touchedInside is touched_lseg_inside_poly: a is on the side s, b is not.
func (m *geoMath) touchedInside(a, b geoPt, s geoLseg, poly []geoPt, start int) bool {
	t := geoLseg{a, b}
	switch {
	case samePoint(a, s[0]):
		return !m.onLseg(t, s[1]) || m.lsegInside(b, s[1], poly, start)
	case samePoint(a, s[1]):
		return !m.onLseg(t, s[0]) || m.lsegInside(b, s[0], poly, start)
	case m.onLseg(t, s[0]):
		return m.lsegInside(b, s[0], poly, start)
	case m.onLseg(t, s[1]):
		return m.lsegInside(b, s[1], poly, start)
	}
	return true
}

func polygonContains(m *geoMath, a, b []geoPt) (in bool) {
	if !boundBox(a).containsBox(boundBox(b)) {
		return false
	}
	geoPath{b, true}.segments(func(s geoLseg) bool {
		in = m.lsegInside(s[0], s[1], a, 0)
		return in
	})
	return in
}

func polygonsOverlap(m *geoMath, a, b []geoPt) bool {
	return boundBox(a).overlaps(boundBox(b)) &&
		(m.crossPaths(geoPath{a, true}, geoPath{b, true}) || m.inside(a[0], b) || m.inside(b[0], a))
}

func polygonCenter(m *geoMath, p []geoPt) (c geoPt) {
	for _, q := range p {
		c = m.addPoint(c, q)
	}
	n := float64(len(p))
	return geoPt{m.div(c[0], n), m.div(c[1], n)}
}

func pathArea(m *geoMath, p geoPath) *float64 {
	if !p.closed {
		return nil
	}
	area := 0.0
	for i, a := range p.points {
		b := p.points[(i+1)%len(p.points)]
		area = m.sub(m.add(area, m.mul(a[0], b[1])), m.mul(a[1], b[0]))
	}
	area = m.div(math.Abs(area), 2)
	return &area
}

func onPath(m *geoMath, p geoPt, path geoPath) (on bool) {
	if path.closed {
		return m.inside(p, path.points)
	}
	path.segments(func(s geoLseg) bool {
		on = geoEqual(m.add(m.distance(p, s[0]), m.distance(p, s[1])), m.distance(s[0], s[1]))
		return !on
	})
	return on
}

func linesPerpendicular(m *geoMath, a, b [3]float64) bool {
	switch {
	case fpZero(a[0]):
		return fpZero(b[1])
	case fpZero(b[0]):
		return fpZero(a[1])
	case fpZero(a[1]):
		return fpZero(b[0])
	case fpZero(b[1]):
		return fpZero(a[0])
	}
	return geoEqual(m.div(m.mul(a[0], b[0]), m.mul(a[1], b[1])), -1)
}

func lineDistance(m *geoMath, a, b [3]float64) float64 {
	if _, ok := m.crossLines(a, b); ok {
		return 0
	}
	usable := func(f float64) bool { return !fpZero(f) && !math.IsNaN(f) }
	ratio := 1.0
	if usable(a[0]) && usable(b[0]) {
		ratio = m.div(a[0], b[0])
	} else if usable(a[1]) && usable(b[1]) {
		ratio = m.div(a[1], b[1])
	}
	return m.div(math.Abs(m.sub(a[2], m.mul(ratio, b[2]))), m.hypot(a[0], a[1]))
}

func geoFloatOrNull(f *float64) Datum {
	if f == nil {
		return NullDatum
	}
	return geoFloat(*f)
}

func geoPointOrNull(p *geoPt) Datum {
	if p == nil {
		return NullDatum
	}
	return geoPoint(*p)
}

// closestPoint is NULL without a distance, as in the functions close_pl and so on.
func closestPoint(p geoPt, d float64) *geoPt {
	if math.IsNaN(d) {
		return nil
	}
	return &p
}

func crossedAt(p geoPt, ok bool) *geoPt {
	if !ok {
		return nil
	}
	return &p
}

func swapped[A, B, R any](f func(*geoMath, A, B) R) func(*geoMath, B, A) R {
	return func(m *geoMath, b B, a A) R { return f(m, a, b) }
}

func compareBounds(f func(a, b geoBox) bool) builtinProc {
	return compareGeo(polygonArg, func(_ *geoMath, a, b []geoPt) bool { return f(boundBox(a), boundBox(b)) })
}

func registerGeoSearch() {
	pointLine := func(m *geoMath, p geoPt, l [3]float64) float64 { _, d := m.closestOnLine(l, p); return d }
	pointLseg := func(m *geoMath, p geoPt, s geoLseg) float64 { _, d := m.closestOnLseg(s, p); return d }
	pointBox := func(m *geoMath, p geoPt, b geoBox) float64 { _, d := m.closestOnBox(b, p); return d }
	lsegBox := func(m *geoMath, s geoLseg, b geoBox) float64 { _, d := m.closestBoxLseg(b, s); return d }
	lsegLine := func(m *geoMath, s geoLseg, l [3]float64) float64 { _, d := m.closestToLine(s, l); return d }
	lsegsParallel := func(m *geoMath, a, b geoLseg) bool { return geoEqual(m.slope(a[0], a[1]), m.slope(b[0], b[1])) }
	lsegsPerpendicular := func(m *geoMath, a, b geoLseg) bool {
		return geoEqual(m.slope(a[0], a[1]), m.inverseSlope(b[0], b[1]))
	}
	linesCross := func(m *geoMath, a, b [3]float64) bool { _, ok := m.crossLines(a, b); return ok }
	linesParallel := func(m *geoMath, a, b [3]float64) bool { return !linesCross(m, a, b) }
	pointIn := func(m *geoMath, p geoPt, poly []geoPt) bool { return m.inside(p, poly) }

	for oid, p := range map[uint32]builtinProc{
		959:  geoBinary(pointArg, lineArg, func(m *geoMath, p geoPt, l [3]float64) bool { return m.onLine(l, p) }, NewBoolDatum), // on_pl
		369:  geoBinary(pointArg, lsegArg, func(m *geoMath, p geoPt, s geoLseg) bool { return m.onLseg(s, p) }, NewBoolDatum),
		137:  geoBinary(pointArg, pathArg, onPath, NewBoolDatum),
		1426: geoBinary(pathArg, pointArg, swapped(onPath), NewBoolDatum),
		960:  geoBinary(lsegArg, lineArg, func(m *geoMath, s geoLseg, l [3]float64) bool { return m.onLine(l, s[0]) && m.onLine(l, s[1]) }, NewBoolDatum),
		372:  geoBinary(lsegArg, boxArg, func(_ *geoMath, s geoLseg, b geoBox) bool { return b.contains(s[0]) && b.contains(s[1]) }, NewBoolDatum),

		1428: geoBinary(polygonArg, pointArg, swapped(pointIn), NewBoolDatum), // poly_contain_pt
		1429: geoBinary(pointArg, polygonArg, pointIn, NewBoolDatum),
		340:  compareGeo(polygonArg, polygonContains),
		345:  compareGeo(polygonArg, swapped(polygonContains)),
		346:  compareGeo(polygonArg, polygonsOverlap),
		341:  compareBounds(func(a, b geoBox) bool { return a.high[0] < b.low[0] }), // poly_left
		342:  compareBounds(func(a, b geoBox) bool { return a.high[0] <= b.high[0] }),
		343:  compareBounds(func(a, b geoBox) bool { return a.low[0] >= b.low[0] }),
		344:  compareBounds(func(a, b geoBox) bool { return a.low[0] > b.high[0] }),
		2566: compareBounds(func(a, b geoBox) bool { return a.high[1] < b.low[1] }), // poly_below
		2567: compareBounds(func(a, b geoBox) bool { return a.high[1] <= b.high[1] }),
		2568: compareBounds(func(a, b geoBox) bool { return a.low[1] >= b.low[1] }),
		2569: compareBounds(func(a, b geoBox) bool { return a.low[1] > b.high[1] }),

		973: compareGeo(pathArg, func(m *geoMath, a, b geoPath) bool {
			return boundBox(a.points).overlaps(boundBox(b.points)) && m.crossPaths(a, b)
		}), // path_inter
		994:  compareGeo(lsegArg, func(m *geoMath, a, b geoLseg) bool { _, ok := m.crossLsegs(a, b); return ok }),
		995:  compareGeo(lsegArg, lsegsParallel),
		1408: compareGeo(lsegArg, lsegsParallel),
		996:  compareGeo(lsegArg, lsegsPerpendicular),
		1409: compareGeo(lsegArg, lsegsPerpendicular),
		1495: compareGeo(lineArg, linesCross),
		1412: compareGeo(lineArg, linesParallel),
		1496: compareGeo(lineArg, linesParallel),
		1413: compareGeo(lineArg, linesPerpendicular),
		1497: compareGeo(lineArg, linesPerpendicular),
		277:  geoBinary(lsegArg, lineArg, func(m *geoMath, s geoLseg, l [3]float64) bool { _, ok := m.lsegCrossesLine(s, l); return ok }, NewBoolDatum), // inter_sl
		278:  geoBinary(lineArg, boxArg, (*geoMath).lineCrossesBox, NewBoolDatum),
		373:  geoBinary(lsegArg, boxArg, func(m *geoMath, s geoLseg, b geoBox) bool { return m.boxCrossesLseg(b, s) }, NewBoolDatum),
		362:  geoBinary(lsegArg, lsegArg, func(m *geoMath, a, b geoLseg) *geoPt { return crossedAt(m.crossLsegs(a, b)) }, geoPointOrNull), // lseg_interpt
		1494: geoBinary(lineArg, lineArg, func(m *geoMath, a, b [3]float64) *geoPt { return crossedAt(m.crossLines(a, b)) }, geoPointOrNull),

		961: geoBinary(pointArg, lineArg, func(m *geoMath, p geoPt, l [3]float64) *geoPt { return closestPoint(m.closestOnLine(l, p)) }, geoPointOrNull), // close_pl
		366: geoBinary(pointArg, lsegArg, func(m *geoMath, p geoPt, s geoLseg) *geoPt { return closestPoint(m.closestOnLseg(s, p)) }, geoPointOrNull),
		367: geoBinary(pointArg, boxArg, func(m *geoMath, p geoPt, b geoBox) *geoPt { return closestPoint(m.closestOnBox(b, p)) }, geoPointOrNull),
		368: geoBinary(lsegArg, boxArg, func(m *geoMath, s geoLseg, b geoBox) *geoPt { return closestPoint(m.closestBoxLseg(b, s)) }, geoPointOrNull),
		1488: geoBinary(lineArg, lsegArg, func(m *geoMath, l [3]float64, s geoLseg) *geoPt {
			if m.slope(s[0], s[1]) == m.lineSlope(l) {
				return nil
			}
			return closestPoint(m.closestToLine(s, l))
		}, geoPointOrNull),
		1489: geoBinary(lsegArg, lsegArg, func(m *geoMath, a, b geoLseg) *geoPt {
			if m.slope(a[0], a[1]) == m.slope(b[0], b[1]) {
				return nil
			}
			return closestPoint(m.closestLsegs(b, a))
		}, geoPointOrNull),

		725:  geoBinary(pointArg, lineArg, pointLine, geoFloat), // dist_pl
		702:  geoBinary(lineArg, pointArg, swapped(pointLine), geoFloat),
		363:  geoBinary(pointArg, lsegArg, pointLseg, geoFloat),
		380:  geoBinary(lsegArg, pointArg, swapped(pointLseg), geoFloat),
		364:  geoBinary(pointArg, boxArg, pointBox, geoFloat),
		357:  geoBinary(boxArg, pointArg, swapped(pointBox), geoFloat),
		365:  geoBinary(lsegArg, boxArg, lsegBox, geoFloat),
		381:  geoBinary(boxArg, lsegArg, swapped(lsegBox), geoFloat),
		727:  geoBinary(lsegArg, lineArg, lsegLine, geoFloat),
		704:  geoBinary(lineArg, lsegArg, swapped(lsegLine), geoFloat),
		371:  geoBinary(pointArg, pathArg, (*geoMath).pointPathDistance, geoFloat),
		421:  geoBinary(pathArg, pointArg, swapped((*geoMath).pointPathDistance), geoFloat),
		3275: geoBinary(pointArg, polygonArg, (*geoMath).pointPolygonDistance, geoFloat),
		3292: geoBinary(polygonArg, pointArg, swapped((*geoMath).pointPolygonDistance), geoFloat),
		728:  geoBinary(circleArg, polygonArg, (*geoMath).circlePolygonDistance, geoFloat),
		785:  geoBinary(polygonArg, circleArg, swapped((*geoMath).circlePolygonDistance), geoFloat),
		239:  geoBinary(lineArg, lineArg, lineDistance, geoFloat),
		361:  geoBinary(lsegArg, lsegArg, func(m *geoMath, a, b geoLseg) float64 { _, d := m.closestLsegs(a, b); return d }, geoFloat),
		370:  geoBinary(pathArg, pathArg, (*geoMath).pathDistance, geoFloatOrNull),
		729: geoBinary(polygonArg, polygonArg, func(m *geoMath, a, b []geoPt) *float64 {
			if polygonsOverlap(m, a, b) {
				return new(float64)
			}
			return m.pathDistance(geoPath{a, true}, geoPath{b, true})
		}, geoFloatOrNull),

		227:  geoUnary(polygonArg, polygonCenter, geoPoint),
		975:  geoUnary(boxArg, boxArea, geoFloat),
		979:  geoUnary(pathArg, pathArea, geoFloatOrNull),
		1468: geoUnary(circleArg, circleArea, geoFloat),
		976:  geoUnary(boxArg, func(m *geoMath, b geoBox) float64 { return m.sub(b.high[0], b.low[0]) }, geoFloat), // box_width
		977:  geoUnary(boxArg, func(m *geoMath, b geoBox) float64 { return m.sub(b.high[1], b.low[1]) }, geoFloat),
		981: geoUnary(boxArg, func(_ *geoMath, b geoBox) geoBox { return b }, func(b geoBox) Datum { // box_diagonal
			return NewStringDatum(lsegCanonicalText(b.high[0], b.high[1], b.low[0], b.low[1]))
		}),
		992: geoBinary(pointArg, pointArg, (*geoMath).slope, geoFloat),
		4067: geoBinary(boxArg, boxArg, func(_ *geoMath, a, b geoBox) geoBox { return boundBox([]geoPt{a.high, a.low, b.high, b.low}) }, func(b geoBox) Datum {
			return NewStringDatum(boxCanonicalText(b.high[0], b.high[1], b.low[0], b.low[1]))
		}),
	} {
		geoProcs[oid] = p
	}
	// The same functions under other names.
	for alias, oid := range map[uint32]uint32{1406: 989, 1407: 990, 1410: 997, 1411: 998, 1414: 1498, 1415: 1499, 1530: 1487, 1531: 987, 1542: 138, 1543: 1472, 1545: 1432, 1556: 1445} {
		p, ok := geoProcs[oid]
		if !ok {
			p = pointProcs[oid]
		}
		geoProcs[alias] = p
	}
}
