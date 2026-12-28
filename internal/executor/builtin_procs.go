package executor

import (
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// builtinProc is a function of pg_proc that is called by its OID, also as an operator.
// The planner has cast the arguments to the declared types and filled in the defaults.
type builtinProc struct {
	fn func(args []Datum) (Datum, error)
	// lax is set for a function that is not strict.
	lax bool
	// typed takes the place of fn if the function has to know the types of its
	// arguments or the settings.
	typed func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error)
}

var builtinProcs = map[uint32]builtinProc{
	207:  {fn: absProc("float4")}, // float4abs
	221:  {fn: absProc("float8")},
	1230: {fn: absProc("int8")},
	1251: {fn: absProc("int4")},
	1253: {fn: absProc("int2")},
	1704: {fn: absProc("numeric")},
	230:  {fn: rootProc("sqrt")}, // dsqrt
	231:  {fn: rootProc("cbrt")},

	2160: {fn: comparePattern(func(c int) bool { return c < 0 })}, // text_pattern_lt
	2161: {fn: comparePattern(func(c int) bool { return c <= 0 })},
	2163: {fn: comparePattern(func(c int) bool { return c >= 0 })},
	2164: {fn: comparePattern(func(c int) bool { return c > 0 })},
	2174: {fn: withoutPadding(comparePattern(func(c int) bool { return c < 0 }))}, // bpchar_pattern_lt
	2175: {fn: withoutPadding(comparePattern(func(c int) bool { return c <= 0 }))},
	2177: {fn: withoutPadding(comparePattern(func(c int) bool { return c >= 0 }))},
	2178: {fn: withoutPadding(comparePattern(func(c int) bool { return c > 0 }))},
	3696: {fn: func(args []Datum) (Datum, error) { // starts_with
		return NewBoolDatum(strings.HasPrefix(args[0].StringValue(), args[1].StringValue())), nil
	}},

	1304: {fn: overlapsProc, lax: true}, // timestamp, timestamptz, time, timetz
	1271: {fn: overlapsProc, lax: true},
	1308: {fn: overlapsProc, lax: true},
	2041: {fn: overlapsProc, lax: true},
	3464: {fn: makeInterval},

	5022: {fn: func(args []Datum) (Datum, error) {
		return moveLSN(args[0], args[1], "cannot add NaN to pg_lsn", numVar.add)
	}}, // pg_lsn_pli
	5023: {fn: func(args []Datum) (Datum, error) {
		return moveLSN(args[1], args[0], "cannot add NaN to pg_lsn", numVar.add)
	}},
	5024: {fn: func(args []Datum) (Datum, error) {
		return moveLSN(args[0], args[1], "cannot subtract NaN from pg_lsn", numVar.sub)
	}}, // pg_lsn_mii
	6103: {fn: func(args []Datum) (Datum, error) { return numericToLSN(args[0], numInt(0), numVar.add) }}, // pg_lsn
}

func init() {
	registerPointMath()
	registerGeoSearch()
	registerFunctionProcs()
	for _, m := range []map[uint32]builtinProc{inetProcs, jsonbProcs, pointProcs, geoProcs, arrayProcs, rangeProcs, floatStateProcs, functionProcs, enumProcs} {
		for oid, p := range m {
			builtinProcs[oid] = p
		}
	}
	oids := make([]uint32, 0, len(builtinProcs))
	for oid := range builtinProcs {
		oids = append(oids, oid)
	}
	parsefunc.Implement(oids)
}

func callBuiltinProc(p builtinProc, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		args[i] = d
	}
	if !p.lax && slices.ContainsFunc(args, Datum.IsNull) {
		return NullDatum, nil
	}
	if p.typed != nil {
		if ctx == nil { // a constant expression
			ctx = &Context{}
		}
		return p.typed(ctx, x, args)
	}
	return p.fn(args)
}

// comparePattern compares the bytes. A char(n) comes without its padding.
func comparePattern(f func(c int) bool) func([]Datum) (Datum, error) {
	return func(args []Datum) (Datum, error) {
		return NewBoolDatum(f(strings.Compare(args[0].StringValue(), args[1].StringValue()))), nil
	}
}

// withoutPadding is fn for the arguments without the blanks at their ends.
func withoutPadding(fn func([]Datum) (Datum, error)) func([]Datum) (Datum, error) {
	return func(args []Datum) (Datum, error) {
		trimmed := make([]Datum, len(args))
		for i, a := range args {
			trimmed[i] = NewStringDatum(strings.TrimRight(a.StringValue(), " "))
		}
		return fn(trimmed)
	}
}

func absProc(typ string) func([]Datum) (Datum, error) {
	return func(args []Datum) (Datum, error) {
		switch typ {
		case "numeric":
			return numericFunction("abs", args)
		case "float4", "float8":
			f, err := floatArg(args[0])
			bits := 64
			if typ == "float4" {
				bits = 32
			}
			return floatTextDatum(PGFloatOut(math.Abs(f), bits)), err
		}
		return integerMath("abs", typ, args)
	}
}

func rootProc(name string) func([]Datum) (Datum, error) {
	return func(args []Datum) (Datum, error) {
		f, err := floatArg(args[0])
		if err != nil {
			return NullDatum, err
		}
		r, err := floatFunction(name, []float64{f})
		if err != nil {
			return NullDatum, err
		}
		return floatTextDatum(PGFloatOut(r, 64)), nil
	}
}

func floatArg(d Datum) (float64, error) {
	f, ok := datumToFloat64(d)
	if !ok {
		return 0, &ExecError{Code: "22P02", Message: `invalid input syntax for type double precision: "` + d.Format() + `"`}
	}
	return f, nil
}

// overlapsProc is overlaps_timestamp, overlaps_time and overlaps_timetz.
func overlapsProc(args []Datum) (Datum, error) {
	var failed error
	greater := func(a, b Datum) bool {
		c, err := compareDatum(a, b, 0)
		if err != nil {
			failed = err
		}
		return c > 0
	}
	// The start of each interval becomes the lesser endpoint, or the only one.
	order := func(start, end Datum) (Datum, Datum) {
		if start.IsNull() || !end.IsNull() && greater(start, end) {
			return end, start
		}
		return start, end
	}
	s1, e1 := order(args[0], args[1])
	s2, e2 := order(args[2], args[3])
	if failed != nil || s1.IsNull() || s2.IsNull() {
		return NullDatum, failed
	}
	if greater(s2, s1) {
		s1, e1, s2, e2 = s2, e2, s1, e1
	}
	// Now s1 >= s2.
	switch later := greater(s1, s2); {
	case e2.IsNull():
		return NullDatum, failed
	case later && greater(e2, s1):
		return NewBoolDatum(true), failed
	case e1.IsNull():
		return NullDatum, failed
	default:
		return NewBoolDatum(!later), failed
	}
}

func moveLSN(lsn, by Datum, nan string, f func(a, b numVar) numVar) (Datum, error) {
	if numericSpecialOf(by) == numNaN {
		return NullDatum, &ExecError{Code: "0A000", Message: nan}
	}
	from, err := parsePgLSN(lsn.StringValue())
	if err != nil {
		return NullDatum, &ExecError{Code: "22P02", Message: `invalid input syntax for type pg_lsn: "` + lsn.StringValue() + `"`}
	}
	return numericToLSN(by, numVar{new(big.Int).SetUint64(from), 0}, f)
}

// numericToLSN is numeric_pg_lsn of f(from, by).
func numericToLSN(by Datum, from numVar, f func(a, b numVar) numVar) (Datum, error) {
	switch numericSpecialOf(by) {
	case numNaN:
		return NullDatum, &ExecError{Code: "0A000", Message: "cannot convert NaN to pg_lsn"}
	case numPInf, numNInf:
		return NullDatum, &ExecError{Code: "0A000", Message: "cannot convert infinity to pg_lsn"}
	}
	n, ok := numVarOf(by)
	if !ok {
		return NullDatum, &ExecError{Code: "22P02", Message: `invalid input syntax for type numeric: "` + by.Format() + `"`}
	}
	r := f(from, n).round(0).m
	if !r.IsUint64() {
		return NullDatum, &ExecError{Code: "22023", Message: "pg_lsn out of range"}
	}
	return NewStringDatum(fmt.Sprintf("%X/%X", r.Uint64()>>32, uint32(r.Uint64()))), nil
}

func makeInterval(args []Datum) (Datum, error) {
	field := func(i int) int64 { return args[i].Int }
	secs, err := floatArg(args[6])
	if err != nil {
		return NullDatum, err
	}
	outOfRange := &ExecError{Code: "22008", Message: "interval out of range"}
	fits := func(v int64) bool { return v == int64(int32(v)) }
	years, weeks := field(0)*12, field(2)*7
	months, days := years+field(1), weeks+field(3)
	if math.IsInf(secs, 0) || math.IsNaN(secs) || !fits(years) || !fits(weeks) || !fits(months) || !fits(days) {
		return NullDatum, outOfRange
	}
	micros := secs * 1000000
	if math.IsInf(micros, 0) {
		return NullDatum, &ExecError{Code: "22003", Message: "value out of range: overflow"}
	}
	micros = math.RoundToEven(micros)
	whole := field(4)*3600000000 + field(5)*60000000
	if micros < math.MinInt64 || micros >= -math.MinInt64 {
		return NullDatum, outOfRange
	}
	total := whole + int64(micros)
	if (total > whole) != (int64(micros) > 0) && int64(micros) != 0 {
		return NullDatum, outOfRange
	}
	if months == math.MaxInt32 && days == math.MaxInt32 && total == math.MaxInt64 || months == math.MinInt32 && days == math.MinInt32 && total == math.MinInt64 {
		return NullDatum, outOfRange
	}
	return NewIntervalDatumFull(int32(months), int32(days), total), nil
}

// The operators of points (geo_ops.c).
var pointProcs = map[uint32]builtinProc{
	131: {fn: comparePoints(func(a, b [2]float64) bool { return fpGt(a[1], b[1]) })},     // point_above
	132: {fn: comparePoints(func(a, b [2]float64) bool { return fpLt(a[0], b[0]) })},     // point_left
	133: {fn: comparePoints(func(a, b [2]float64) bool { return fpGt(a[0], b[0]) })},     // point_right
	134: {fn: comparePoints(func(a, b [2]float64) bool { return fpLt(a[1], b[1]) })},     // point_below
	135: {fn: comparePoints(samePoint)},                                                  // point_eq
	988: {fn: comparePoints(func(a, b [2]float64) bool { return !samePoint(a, b) })},     // point_ne
	989: {fn: comparePoints(func(a, b [2]float64) bool { return geoEqual(a[0], b[0]) })}, // point_vert
	990: {fn: comparePoints(func(a, b [2]float64) bool { return geoEqual(a[1], b[1]) })}, // point_horiz
	991: geoBinary(pointArg, pointArg, (*geoMath).distance, geoFloat),
}

// pointMath are the operations of a point with a point, box, path or circle, by the OIDs
// of their functions.
var pointMath = []struct {
	point, box, path, circle uint32
	f                        func(m *geoMath, a, b [2]float64) [2]float64
	radius                   func(m *geoMath, r, length float64) float64
}{
	{1441, 1422, 1436, 1146, (*geoMath).addPoint, nil},
	{1442, 1423, 1437, 1147, (*geoMath).subPoint, nil},
	{1443, 1424, 1438, 1148, (*geoMath).mulPoint, (*geoMath).mul},
	{1444, 1425, 1439, 1149, (*geoMath).divPoint, (*geoMath).div},
}

func registerPointMath() {
	for _, op := range pointMath {
		pointProcs[op.point] = movedBy(func(m *geoMath, text string, by [2]float64) (Datum, error) {
			p, err := pointArg(text)
			if err != nil {
				return NullDatum, err
			}
			p = op.f(m, p, by)
			return NewStringDatum(pointCanonicalText(p[0], p[1])), nil
		})
		pointProcs[op.box] = movedBy(func(m *geoMath, text string, by [2]float64) (Datum, error) {
			hx, hy, lx, ly, ok := parseBoxLiteral(text)
			if !ok {
				return NullDatum, badGeoText("box", text)
			}
			h, l := op.f(m, [2]float64{hx, hy}, by), op.f(m, [2]float64{lx, ly}, by)
			for i := range h { // box_construct
				if !(h[i] > l[i] || math.IsNaN(h[i]) && !math.IsNaN(l[i])) {
					h[i], l[i] = l[i], h[i]
				}
			}
			return NewStringDatum(boxCanonicalText(h[0], h[1], l[0], l[1])), nil
		})
		pointProcs[op.path] = movedBy(func(m *geoMath, text string, by [2]float64) (Datum, error) {
			points, closed, bad := parsePathLiteral(text)
			if bad != nil {
				return NullDatum, bad
			}
			for i := range points {
				points[i] = op.f(m, points[i], by)
			}
			return NewStringDatum(pathCanonicalText(points, closed)), nil
		})
		pointProcs[op.circle] = movedBy(func(m *geoMath, text string, by [2]float64) (Datum, error) {
			x, y, r, ok := parseCircleLiteral(text)
			if !ok {
				return NullDatum, badGeoText("circle", text)
			}
			center := op.f(m, [2]float64{x, y}, by)
			if op.radius != nil {
				r = op.radius(m, r, m.hypot(by[0], by[1]))
			}
			return NewStringDatum(circleCanonicalText(center[0], center[1], r)), nil
		})
	}
}

func badGeoText(typ, text string) error {
	return &ExecError{Code: "22P02", Message: "invalid input syntax for type " + typ + `: "` + text + `"`}
}

// movedBy wraps an operation whose right operand is a point.
func movedBy(f func(m *geoMath, text string, by [2]float64) (Datum, error)) builtinProc {
	return builtinProc{fn: func(args []Datum) (Datum, error) {
		by, err := pointArg(args[1].StringValue())
		if err != nil {
			return NullDatum, err
		}
		var m geoMath
		d, err := f(&m, args[0].StringValue(), by)
		if err == nil {
			err = m.err
		}
		return d, err
	}}
}

const geoEpsilon = 1.0e-06

// geoEqual is FPeq.
func geoEqual(a, b float64) bool { return a == b || math.Abs(a-b) <= geoEpsilon }

// samePoint is point_eq_point.
func samePoint(a, b [2]float64) bool {
	if math.IsNaN(a[0]) || math.IsNaN(a[1]) || math.IsNaN(b[0]) || math.IsNaN(b[1]) {
		same := func(x, y float64) bool { return x == y || math.IsNaN(x) && math.IsNaN(y) }
		return same(a[0], b[0]) && same(a[1], b[1])
	}
	return geoEqual(a[0], b[0]) && geoEqual(a[1], b[1])
}

func pointArg(text string) (p [2]float64, err error) {
	x, y, bad := parsePointLiteral(text)
	if bad != nil {
		return p, bad
	}
	return [2]float64{x, y}, nil
}

func pointArgs(args []Datum) (a, b [2]float64, err error) {
	if a, err = pointArg(args[0].StringValue()); err == nil {
		b, err = pointArg(args[1].StringValue())
	}
	return a, b, err
}

func comparePoints(f func(a, b [2]float64) bool) func([]Datum) (Datum, error) {
	return func(args []Datum) (Datum, error) {
		a, b, err := pointArgs(args)
		return NewBoolDatum(f(a, b)), err
	}
}

// geoMath computes with the checks of float8_pl and the like (utils/float.h), and keeps
// the first error.
type geoMath struct{ err error }

func (m *geoMath) check(r float64, inf, zero bool) float64 {
	if m.err == nil && math.IsInf(r, 0) && !inf {
		m.err = &ExecError{Code: "22003", Message: "value out of range: overflow"}
	}
	if m.err == nil && r == 0 && !zero {
		m.err = &ExecError{Code: "22003", Message: "value out of range: underflow"}
	}
	return r
}

func (m *geoMath) add(a, b float64) float64 {
	return m.check(a+b, math.IsInf(a, 0) || math.IsInf(b, 0), true)
}
func (m *geoMath) sub(a, b float64) float64 {
	return m.check(a-b, math.IsInf(a, 0) || math.IsInf(b, 0), true)
}
func (m *geoMath) mul(a, b float64) float64 {
	return m.check(a*b, math.IsInf(a, 0) || math.IsInf(b, 0), a == 0 || b == 0)
}

func (m *geoMath) div(a, b float64) float64 {
	if b == 0 && !math.IsNaN(a) {
		if m.err == nil {
			m.err = &ExecError{Code: "22012", Message: "division by zero"}
		}
		return 0
	}
	return m.check(a/b, math.IsInf(a, 0), a == 0 || math.IsInf(b, 0))
}

func (m *geoMath) addPoint(a, b [2]float64) [2]float64 {
	return [2]float64{m.add(a[0], b[0]), m.add(a[1], b[1])}
}

func (m *geoMath) subPoint(a, b [2]float64) [2]float64 {
	return [2]float64{m.sub(a[0], b[0]), m.sub(a[1], b[1])}
}

func (m *geoMath) mulPoint(a, b [2]float64) [2]float64 {
	return [2]float64{m.sub(m.mul(a[0], b[0]), m.mul(a[1], b[1])), m.add(m.mul(a[0], b[1]), m.mul(a[1], b[0]))}
}

func (m *geoMath) divPoint(a, b [2]float64) [2]float64 {
	div := m.add(m.mul(b[0], b[0]), m.mul(b[1], b[1]))
	return [2]float64{m.div(m.add(m.mul(a[0], b[0]), m.mul(a[1], b[1])), div), m.div(m.sub(m.mul(a[1], b[0]), m.mul(a[0], b[1])), div)}
}

// hypot is pg_hypot.
func (m *geoMath) hypot(x, y float64) float64 {
	if math.IsInf(x, 0) || math.IsInf(y, 0) {
		return math.Inf(1)
	}
	if math.IsNaN(x) || math.IsNaN(y) {
		return math.NaN()
	}
	x, y = math.Abs(x), math.Abs(y)
	if x < y {
		x, y = y, x
	}
	if y == 0 {
		return x
	}
	yx := y / x
	return m.check(x*math.Sqrt(1+float64(yx*yx)), false, false)
}

// The functions of jsonb (jsonb_op.c, jsonfuncs.c).
var jsonbProcs = map[uint32]builtinProc{
	3210: {fn: jsonTypeof}, // jsonb_typeof
	3968: {fn: jsonTypeof},
	3207: {fn: jsonArrayLength}, // jsonb_array_length
	3956: {fn: jsonArrayLength},
	3262: {fn: func(args []Datum) (Datum, error) { // jsonb_strip_nulls
		v, err := parseJSONBText(args[0].StringValue())
		if err != nil {
			return NullDatum, err
		}
		var b strings.Builder
		err = appendJSONBCanonical(&b, stripJSONNulls(v, len(args) > 1 && args[1].BoolValue()))
		return NewStringDatum(b.String()), err
	}},
	3261: {fn: func(args []Datum) (Datum, error) { // json_strip_nulls
		v, err := parseJSONBText(args[0].StringValue())
		if err != nil {
			return NullDatum, err
		}
		var b strings.Builder
		err = appendJSONCompact(&b, stripJSONNulls(v, len(args) > 1 && args[1].BoolValue()))
		return NewStringDatum(b.String()), err
	}},
	4047: {fn: func(args []Datum) (Datum, error) { // jsonb_exists
		has, err := jsonbKeys(args[0])
		return NewBoolDatum(err == nil && has(args[1].StringValue())), err
	}},
	4048: {fn: jsonbExists(false)}, // jsonb_exists_any
	4049: {fn: jsonbExists(true)},
	3302: {fn: func(args []Datum) (Datum, error) { // jsonb_delete
		return jsonbDeleteKeys(args[0], []string{args[1].StringValue()})
	}},
	3343: {fn: func(args []Datum) (Datum, error) { // jsonb_delete(jsonb, text[])
		keys, nulls, err := oneDimTextArray(args[1])
		if err != nil {
			return NullDatum, err
		}
		given := keys[:0]
		for i, k := range keys {
			if !nulls[i] {
				given = append(given, k)
			}
		}
		return jsonbDeleteKeys(args[0], given)
	}},
	3303: {fn: jsonbDeleteIndex},
	3304: {fn: jsonbDeletePath},
	3305: {fn: jsonbSet},
	3579: {fn: jsonbInsert},
}

func jsonTypeof(args []Datum) (Datum, error) {
	v, err := parseJSONBText(args[0].StringValue())
	return NewStringDatum([...]string{"null", "boolean", "number", "string", "array", "object"}[v.kind]), err
}

func jsonArrayLength(args []Datum) (Datum, error) {
	v, err := parseJSONBText(args[0].StringValue())
	switch {
	case err != nil:
		return NullDatum, err
	case v.kind == jsonbArray:
		return NewIntDatum(int64(len(v.arr))), nil
	case v.kind == jsonbObject:
		return NullDatum, &ExecError{Code: "22023", Message: "cannot get array length of a non-array"}
	}
	return NullDatum, &ExecError{Code: "22023", Message: "cannot get array length of a scalar"}
}

// stripJSONNulls leaves out the fields that are null, and with inArrays the elements.
func stripJSONNulls(v jsonbValue, inArrays bool) jsonbValue {
	var arr []jsonbValue
	for _, e := range v.arr {
		if !inArrays || e.kind != jsonbNull {
			arr = append(arr, stripJSONNulls(e, inArrays))
		}
	}
	var obj []jsonbMember
	for _, m := range v.obj {
		if m.val.kind != jsonbNull {
			obj = append(obj, jsonbMember{key: m.key, val: stripJSONNulls(m.val, inArrays)})
		}
	}
	v.arr, v.obj = arr, obj
	return v
}

// appendJSONCompact writes v as json_strip_nulls does: no blanks, the numbers and the
// order of the fields as they were.
func appendJSONCompact(b *strings.Builder, v jsonbValue) error {
	switch v.kind {
	case jsonbNumber:
		b.WriteString(v.num)
	case jsonbArray:
		b.WriteByte('[')
		for i, e := range v.arr {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := appendJSONCompact(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case jsonbObject:
		b.WriteByte('{')
		for i, m := range v.obj {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := appendJSONBCanonical(b, jsonbValue{kind: jsonbString, str: m.key}); err != nil {
				return err
			}
			b.WriteByte(':')
			if err := appendJSONCompact(b, m.val); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return appendJSONBCanonical(b, v)
	}
	return nil
}

func jsonbKeys(d Datum) (func(string) bool, error) {
	v, err := parseJSONBText(d.StringValue())
	return func(key string) bool {
		isKey := func(e jsonbValue) bool { return e.kind == jsonbString && e.str == key }
		return isKey(v) || slices.ContainsFunc(v.arr, isKey) || slices.ContainsFunc(v.obj, func(m jsonbMember) bool { return m.key == key })
	}, err
}

func jsonbExists(all bool) func([]Datum) (Datum, error) {
	return func(args []Datum) (Datum, error) {
		has, err := jsonbKeys(args[0])
		if err != nil {
			return NullDatum, err
		}
		keys, nulls, err := textArrayElems(args[1])
		if err != nil {
			return NullDatum, err
		}
		for i, k := range keys {
			if !nulls[i] && has(k) != all {
				return NewBoolDatum(!all), nil
			}
		}
		return NewBoolDatum(all), nil
	}
}

func textArrayElems(d Datum) (elems []string, nulls []bool, err error) {
	v, err := arrayValueOf(d.StringValue(), ',')
	for _, e := range v.Elems {
		elems, nulls = append(elems, e.Text), append(nulls, e.Null)
	}
	return elems, nulls, err
}

// oneDimTextArray is textArrayElems for an array of one dimension.
func oneDimTextArray(d Datum) (elems []string, nulls []bool, err error) {
	if v, err := arrayValueOf(d.StringValue(), ','); err != nil || len(v.Dims) > 1 {
		if err == nil {
			err = &ExecError{Code: "2202E", Message: "wrong number of array subscripts"}
		}
		return nil, nil, err
	}
	return textArrayElems(d)
}

// jsonbContainer reads a value of which a part shall go.
func jsonbContainer(d Datum, what string) (jsonbValue, error) {
	v, err := parseJSONBText(d.StringValue())
	if err == nil && v.kind != jsonbArray && v.kind != jsonbObject {
		err = &ExecError{Code: "22023", Message: "cannot delete " + what + " scalar"}
	}
	return v, err
}

func jsonbResult(v jsonbValue) (Datum, error) {
	var b strings.Builder
	if err := appendJSONBCanonical(&b, v); err != nil {
		return NullDatum, invalidJSONBError()
	}
	return NewStringDatum(b.String()), nil
}

func jsonbDeleteKeys(d Datum, keys []string) (Datum, error) {
	v, err := jsonbContainer(d, "from")
	if err != nil {
		return NullDatum, err
	}
	v.arr = slices.DeleteFunc(v.arr, func(e jsonbValue) bool { return e.kind == jsonbString && slices.Contains(keys, e.str) })
	v.obj = slices.DeleteFunc(v.obj, func(m jsonbMember) bool { return slices.Contains(keys, m.key) })
	return jsonbResult(v)
}

func jsonbDeleteIndex(args []Datum) (Datum, error) {
	v, err := jsonbContainer(args[0], "from")
	if err != nil {
		return NullDatum, err
	}
	if v.kind == jsonbObject {
		return NullDatum, &ExecError{Code: "22023", Message: "cannot delete from object using integer index"}
	}
	i := args[1].Int
	if i < 0 {
		i += int64(len(v.arr))
	}
	if i >= 0 && i < int64(len(v.arr)) {
		v.arr = slices.Delete(v.arr, int(i), int(i)+1)
	}
	return jsonbResult(v)
}

func jsonbDeletePath(args []Datum) (Datum, error) {
	path, nulls, err := oneDimTextArray(args[1])
	if err != nil {
		return NullDatum, err
	}
	v, err := jsonbContainer(args[0], "path in")
	if err != nil {
		return NullDatum, err
	}
	if len(path) > 0 && len(v.arr)+len(v.obj) > 0 {
		if err := deletePath(&v, path, nulls, 0); err != nil {
			return NullDatum, err
		}
	}
	return jsonbResult(v)
}

// deletePath is setPath with JB_PATH_DELETE.
func deletePath(v *jsonbValue, path []string, nulls []bool, level int) error {
	if nulls[level] {
		return &ExecError{Code: "22004", Message: "path element at position " + itoa(level+1) + " is null"}
	}
	last := level == len(path)-1
	switch v.kind {
	case jsonbObject:
		i := slices.IndexFunc(v.obj, func(m jsonbMember) bool { return m.key == path[level] })
		if i < 0 {
			return nil
		}
		if last {
			v.obj = slices.Delete(v.obj, i, i+1)
			return nil
		}
		return deletePath(&v.obj[i].val, path, nulls, level+1)
	case jsonbArray:
		i, ok := pathIndex(path[level])
		if !ok {
			return &ExecError{Code: "22P02", Message: "path element at position " + itoa(level+1) + ` is not an integer: "` + path[level] + `"`}
		}
		if i < 0 {
			i += len(v.arr)
		}
		if i < 0 || i >= len(v.arr) {
			return nil
		}
		if last {
			v.arr = slices.Delete(v.arr, i, i+1)
			return nil
		}
		return deletePath(&v.arr[i], path, nulls, level+1)
	}
	return nil
}
