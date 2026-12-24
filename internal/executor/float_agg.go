package executor

import (
	"math"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// The aggregates over float4 and float8 (float.c). Their transition values are
// doubles: aggRuntime's floatSx and floatM2 are Sx and Sxx of float8_accum, the
// regr fields those of float8_regr_accum, count and regrN are N.

type floatAggKind uint8

const (
	notFloat floatAggKind = iota
	isFloat4
	isFloat8
)

// floatAggInput tells whether an aggregate over the type name calculates with
// floating-point numbers.
func floatAggInput(name string) floatAggKind {
	switch name {
	case "float8", "double precision", "float", "double":
		return isFloat8
	case "float4", "real":
		return isFloat4
	case "int2", "int4", "int8", "integer", "bigint", "numeric", "interval":
		return notFloat
	}
	if l := strings.ToLower(name); l != name {
		return floatAggInput(l)
	}
	return notFloat
}

var exactPowersOfTen = [...]float64{1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10,
	1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18, 1e19, 1e20, 1e21, 1e22}

// floatAggValue is the value of a float4 or float8. ok is false if d is no number.
func floatAggValue(d Datum, kind floatAggKind) (f float64, ok bool) {
	switch d.Kind {
	case KindInt:
		f = float64(d.Int)
	case KindNumeric:
		// The quotient of two exact doubles is the nearest double.
		if d.Flags == 0 && d.Int > -1<<53 && d.Int < 1<<53 && d.Scale >= 0 && int(d.Scale) < len(exactPowersOfTen) {
			f = float64(d.Int) / exactPowersOfTen[d.Scale]
			break
		}
		f, _ = strconv.ParseFloat(numericText(d), 64)
	case KindString:
		var err error
		if f, err = strconv.ParseFloat(strings.TrimSpace(d.StringValue()), 64); err != nil && !math.IsInf(f, 0) {
			return 0, false
		}
	default:
		return 0, false
	}
	if kind == isFloat4 {
		f = float64(float32(f))
	}
	return f, true
}

// floatPair is an input: a value, or Y and X of an aggregate over pairs.
type floatPair [2]float64

type floatInput struct {
	values []floatPair
	keys   [][]Datum
}

// floatTransition adds v to the state, or keeps it if the input has to be sorted
// first: the sum of doubles depends on the order.
func (o *aggregateOp) floatTransition(st *aggRuntime, call *optimizer.AggregateCall, idx int, slot TupleSlot, v floatPair) error {
	if !sortsAggInput(call) {
		return st.addFloat(call, v)
	}
	arg := NullDatum
	if len(call.OrderBy) == 0 {
		var err error
		if arg, err = o.aggEvalList(o.aggArgNodes, idx, call.Arg, slot); err != nil {
			return err
		}
	}
	keys, err := o.aggInputKeys(call, arg, idx, slot)
	if err != nil {
		return err
	}
	if st.floatInput == nil {
		st.floatInput = &floatInput{}
	}
	st.floatInput.values = append(st.floatInput.values, v)
	st.floatInput.keys = append(st.floatInput.keys, keys)
	return nil
}

// addFloatInput returns the state with the sorted input added.
func (st *aggRuntime) addFloatInput(compare sortCompare, call *optimizer.AggregateCall) (*aggRuntime, error) {
	out := *st
	out.floatInput = nil
	for _, i := range aggOrderBySortedIdx(st.floatInput.keys, aggInputSort(call), compare) {
		if err := out.addFloat(call, st.floatInput.values[i]); err != nil {
			return nil, err
		}
	}
	return &out, nil
}

func (st *aggRuntime) addFloat(call *optimizer.AggregateCall, v floatPair) error {
	switch normalizeAggName(call.Name) {
	case "sum":
		return st.addFloatSum(v[0], floatAggInput(call.InputType.Name))
	case "avg", "var_pop", "var_samp", "stddev_pop", "stddev_samp", "stddev", "variance":
		st.hasValue = true
		return st.accumFloat(v[0])
	}
	return st.accumRegr(v[0], v[1])
}

// addFloatSum is float8pl or float4pl as the transition function of sum.
func (st *aggRuntime) addFloatSum(f float64, kind floatAggKind) error {
	if !st.hasValue {
		st.floatSx, st.hasValue = f, true
		return nil
	}
	sum := st.floatSx + f
	if kind == isFloat4 {
		sum = float64(float32(st.floatSx) + float32(f))
	}
	if math.IsInf(sum, 0) && !math.IsInf(st.floatSx, 0) && !math.IsInf(f, 0) {
		return errFloatOverflow
	}
	st.floatSx = sum
	return nil
}

// accumFloat is float8_accum.
func (st *aggRuntime) accumFloat(f float64) error {
	n0, sx0 := float64(st.count), st.floatSx
	st.count++
	st.floatSx += f
	if n0 == 0 {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			st.floatM2 = math.NaN()
		}
		return nil
	}
	n := n0 + 1
	tmp := f*n - st.floatSx
	st.floatM2 += tmp * tmp / (n * n0)
	if math.IsInf(st.floatSx, 0) || math.IsInf(st.floatM2, 0) {
		if !math.IsInf(sx0, 0) && !math.IsInf(f, 0) {
			return errFloatOverflow
		}
		st.floatM2 = math.NaN()
	}
	return nil
}

// combineFloat is float8_combine. It leaves the counts to its caller.
func (st *aggRuntime) combineFloat(src *aggRuntime) error {
	switch {
	case src.count == 0:
	case st.count == 0:
		st.floatSx, st.floatM2 = src.floatSx, src.floatM2
	default:
		n1, n2 := float64(st.count), float64(src.count)
		sx, err := combineSx(st.floatSx, src.floatSx)
		if err != nil {
			return err
		}
		tmp := st.floatSx/n1 - src.floatSx/n2
		sxx, err := combineSxx(st.floatM2, src.floatM2, n1*n2*tmp*tmp/(n1+n2))
		if err != nil {
			return err
		}
		st.floatSx, st.floatM2 = sx, sxx
	}
	return nil
}

func combineSx(a, b float64) (float64, error) {
	s := a + b
	if math.IsInf(s, 0) && !math.IsInf(a, 0) && !math.IsInf(b, 0) {
		return 0, errFloatOverflow
	}
	return s, nil
}

func combineSxx(a, b, d float64) (float64, error) {
	s := a + b + d
	if math.IsInf(s, 0) && !math.IsInf(a, 0) && !math.IsInf(b, 0) {
		return 0, errFloatOverflow
	}
	return s, nil
}

// accumRegr is float8_regr_accum.
func (st *aggRuntime) accumRegr(y, x float64) error {
	n0, sx0, sy0 := float64(st.regrN), st.regrSx, st.regrSy
	st.regrN++
	st.regrSx += x
	st.regrSy += y
	special := func(f float64) bool { return math.IsNaN(f) || math.IsInf(f, 0) }
	if n0 == 0 {
		if special(x) {
			st.regrSxx, st.regrSxy = math.NaN(), math.NaN()
		}
		if special(y) {
			st.regrSyy, st.regrSxy = math.NaN(), math.NaN()
		}
		return nil
	}
	n := n0 + 1
	tmpX, tmpY := x*n-st.regrSx, y*n-st.regrSy
	scale := 1 / (n * n0)
	st.regrSxx += tmpX * tmpX * scale
	st.regrSyy += tmpY * tmpY * scale
	st.regrSxy += tmpX * tmpY * scale
	inf := func(f float64) bool { return math.IsInf(f, 0) }
	if inf(st.regrSx) || inf(st.regrSxx) || inf(st.regrSy) || inf(st.regrSyy) || inf(st.regrSxy) {
		finiteX, finiteY := !inf(sx0) && !inf(x), !inf(sy0) && !inf(y)
		if (inf(st.regrSx) || inf(st.regrSxx)) && finiteX || (inf(st.regrSy) || inf(st.regrSyy)) && finiteY ||
			inf(st.regrSxy) && finiteX && finiteY {
			return errFloatOverflow
		}
		for _, s := range []*float64{&st.regrSxx, &st.regrSyy, &st.regrSxy} {
			if inf(*s) {
				*s = math.NaN()
			}
		}
	}
	return nil
}

// combineRegr is float8_regr_combine.
func (st *aggRuntime) combineRegr(src *aggRuntime) error {
	if src.regrN == 0 {
		return nil
	}
	if st.regrN == 0 {
		st.regrN, st.regrSx, st.regrSxx = src.regrN, src.regrSx, src.regrSxx
		st.regrSy, st.regrSyy, st.regrSxy = src.regrSy, src.regrSyy, src.regrSxy
		return nil
	}
	n1, n2 := float64(st.regrN), float64(src.regrN)
	n := n1 + n2
	dx, dy := st.regrSx/n1-src.regrSx/n2, st.regrSy/n1-src.regrSy/n2
	var errs [5]error
	st.regrSx, errs[0] = combineSx(st.regrSx, src.regrSx)
	st.regrSxx, errs[1] = combineSxx(st.regrSxx, src.regrSxx, n1*n2*dx*dx/n)
	st.regrSy, errs[2] = combineSx(st.regrSy, src.regrSy)
	st.regrSyy, errs[3] = combineSxx(st.regrSyy, src.regrSyy, n1*n2*dy*dy/n)
	st.regrSxy, errs[4] = combineSxx(st.regrSxy, src.regrSxy, n1*n2*dx*dy/n)
	st.regrN += src.regrN
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// finishRegr is the final function of the aggregate name over pairs of numbers.
func (st *aggRuntime) finishRegr(name string) Datum {
	n := float64(st.regrN)
	if name == "regr_count" {
		return NewIntDatum(st.regrN)
	}
	if st.regrN < 1 || name == "covar_samp" && st.regrN < 2 {
		return NullDatum
	}
	switch name {
	case "regr_avgx":
		return floatAggDatum(st.regrSx / n)
	case "regr_avgy":
		return floatAggDatum(st.regrSy / n)
	case "regr_sxx":
		return floatAggDatum(st.regrSxx)
	case "regr_syy":
		return floatAggDatum(st.regrSyy)
	case "regr_sxy":
		return floatAggDatum(st.regrSxy)
	case "covar_pop":
		return floatAggDatum(st.regrSxy / n)
	case "covar_samp":
		return floatAggDatum(st.regrSxy / (n - 1))
	}
	if st.regrSxx == 0 || name == "corr" && st.regrSyy == 0 {
		return NullDatum
	}
	switch name {
	case "corr":
		return floatAggDatum(st.regrSxy / math.Sqrt(st.regrSxx*st.regrSyy))
	case "regr_r2":
		if st.regrSyy == 0 {
			return floatAggDatum(1)
		}
		return floatAggDatum((st.regrSxy * st.regrSxy) / (st.regrSxx * st.regrSyy))
	case "regr_slope":
		return floatAggDatum(st.regrSxy / st.regrSxx)
	case "regr_intercept":
		return floatAggDatum((st.regrSy - st.regrSx*st.regrSxy/st.regrSxx) / n)
	}
	return NullDatum
}
