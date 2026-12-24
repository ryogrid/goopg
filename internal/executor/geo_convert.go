package executor

import (
	"math"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// geoConvert converts a geometric value to another geometric type: the functions of
// geo_ops.c behind the casts, such as box(polygon). ok is false if there is none.
func geoConvert(s, from, to string) (out Datum, ok bool, err error) {
	var pts [][2]float64
	closed := true
	from, to = strings.ToLower(from), strings.ToLower(to)
	var perr *ExecError
	switch from + " " + to {
	case "point box":
		pts = make([][2]float64, 1)
		pts[0][0], pts[0][1], perr = parsePointLiteral(s)
	case "lseg point":
		pts = make([][2]float64, 2)
		pts[0][0], pts[0][1], pts[1][0], pts[1][1], perr = parseLsegLiteral(s)
	case "box point", "box lseg", "box polygon", "box circle":
		hx, hy, lx, ly, valid := parseBoxLiteral(s)
		if !valid {
			return NullDatum, false, nil
		}
		pts = [][2]float64{{hx, hy}, {lx, ly}}
	case "path polygon":
		pts, closed, perr = parsePathLiteral(s)
	case "polygon point", "polygon path", "polygon box", "polygon circle":
		pts, perr = parsePolygonLiteral(s)
	case "circle point", "circle box":
		x, y, r, valid := parseCircleLiteral(s)
		if !valid {
			return NullDatum, false, nil
		}
		if to == "point" {
			return NewStringDatum(pointCanonicalText(x, y)), true, nil
		}
		d := r / math.Sqrt(2)
		out, err = finiteGeo(boxCanonicalText(x+d, y+d, x-d, y-d), x+d, y+d, x-d, y-d)
		return out, true, err
	case "circle polygon":
		out, err = circlePolygon(12, s)
		return out, true, err
	default:
		return NullDatum, false, nil
	}
	if perr != nil {
		return NullDatum, true, perr
	}
	n := float64(len(pts))
	var x, y float64 // the center
	for _, p := range pts {
		x, y = x+p[0], y+p[1]
	}
	x, y = x/n, y/n
	switch to {
	case "point":
		out, err = finiteGeo(pointCanonicalText(x, y), x, y)
	case "lseg":
		out = NewStringDatum(lsegCanonicalText(pts[0][0], pts[0][1], pts[1][0], pts[1][1]))
	case "path":
		out = NewStringDatum(pathCanonicalText(pts, true))
	case "box":
		h, l := pts[0], pts[0]
		for _, p := range pts[1:] {
			h = [2]float64{math.Max(h[0], p[0]), math.Max(h[1], p[1])}
			l = [2]float64{math.Min(l[0], p[0]), math.Min(l[1], p[1])}
		}
		out = NewStringDatum(boxCanonicalText(h[0], h[1], l[0], l[1]))
	case "polygon":
		if !closed {
			return NullDatum, true, &ExecError{Code: "22023", Message: "open path cannot be converted to polygon"}
		}
		if from == "box" {
			h, l := pts[0], pts[1]
			pts = [][2]float64{l, {l[0], h[1]}, h, {h[0], l[1]}}
		}
		out = NewStringDatum(polygonCanonicalText(pts))
	case "circle":
		r := 0.0
		if from == "box" {
			r = math.Hypot(x-pts[0][0], y-pts[0][1])
		} else {
			for _, p := range pts {
				r += math.Hypot(p[0]-x, p[1]-y)
			}
			r /= n
		}
		out, err = finiteGeo(circleCanonicalText(x, y, r), x, y, r)
	}
	return out, true, err
}

// circlePolygon is circle_poly: a polygon of n points on the circle.
func circlePolygon(n int64, circle string) (Datum, error) {
	x, y, r, ok := parseCircleLiteral(circle)
	switch {
	case !ok:
		return NullDatum, nil
	case math.Abs(r) <= 1.0e-06: // FPzero
		return NullDatum, &ExecError{Code: "0A000", Message: "cannot convert circle with radius zero to polygon"}
	case n < 2:
		return NullDatum, &ExecError{Code: "22023", Message: "must request at least 2 points"}
	case n >= math.MaxInt32/16-2:
		return NullDatum, &ExecError{Code: "54000", Message: "too many points requested"}
	}
	step := 2 * math.Pi / float64(n)
	pts := make([][2]float64, n)
	for i := range pts {
		sin, cos := math.Sincos(step * float64(i))
		pts[i] = [2]float64{x - r*cos, y + r*sin}
	}
	return NewStringDatum(polygonCanonicalText(pts)), nil
}

// finiteGeo is the check of float8_pl and its like for the coordinates of a result.
func finiteGeo(text string, vs ...float64) (Datum, error) {
	for _, v := range vs {
		if math.IsInf(v, 0) && !strings.Contains(strings.ToLower(text), "nan") {
			return NullDatum, &ExecError{Code: "22003", Message: "value out of range: overflow"}
		}
	}
	return NewStringDatum(text), nil
}

func isGeoTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "point", "box", "lseg", "path", "polygon", "circle":
		return true
	}
	return false
}

// evalGeoFunc evaluates name(value), which converts a value of another geometric type,
// polygon(points, circle) and circle(point, radius).
func evalGeoFunc(x *optimizer.FuncCall, slot SlotView, ctx *Context, name string) (Datum, error) {
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		var err error
		if args[i], err = evalExprSlot(a, slot, ctx); err != nil {
			return NullDatum, err
		}
		if args[i].IsNull() {
			return NullDatum, nil
		}
	}
	if len(args) == 2 && name == "polygon" {
		return circlePolygon(args[0].Int, args[1].StringValue())
	}
	if len(args) == 2 && name == "circle" { // cr_circle
		px, py, perr := parsePointLiteral(args[0].StringValue())
		if r, ok := datumAsFloat64(args[1]); ok && perr == nil {
			return NewStringDatum(circleCanonicalText(px, py, r)), nil
		}
	}
	if len(args) == 1 {
		from := optimizer.ExprType(x.Args[0]).Name
		if _, literal := x.Args[0].(*optimizer.StringConst); literal {
			return evalCast(args[0], name, x.Args[0].Pos(), ctx) // box('...') is a cast
		}
		if out, ok, err := geoConvert(args[0].StringValue(), from, name); ok {
			return out, err
		}
	}
	return NullDatum, &ExecError{Code: "42883", Pos: x.Pos(), Message: "function " + name + " does not exist"}
}
