package executor

import (
	"math"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/misc"
)

// probeValue is probeBound for an equality qual.
func (ctx *Context) probeValue(col *catalog.Column, v Datum, e optimizer.Expr) (Datum, error) {
	v, _, err := ctx.probeBound(col, parser.OpEq, v, e)
	return v, err
}

// probeBound returns the index qual `col op v` with a value that the column's
// type can hold, because an index key is formed with that type. PG compares an
// index key with a value of another type by the cross-type operators of the
// operator family, so a value out of the range of the column is no error: the
// qual is then true for every value of the column, or for none. The first is
// returned as a comparison with the end of the range, the second as NULL. A value
// between two values of the column's type becomes the lower one for < and >, with
// the operator <= or >. e is the expression of v.
func (ctx *Context) probeBound(col *catalog.Column, op parser.OpCode, v Datum, e optimizer.Expr) (Datum, parser.OpCode, error) {
	switch v.Kind {
	case KindInt:
		if col.Type.IsArray {
			return v, op, nil
		}
		lo, hi := int64(math.MinInt32), int64(math.MaxInt32)
		if isInt2Type(col.Type.Name) {
			lo, hi = math.MinInt16, math.MaxInt16
		} else if !isInt4Type(col.Type.Name) {
			if isFloat4TypeName(col.Type.Name) && floatAggInput(optimizer.ExprType(e).Name) == isFloat8 {
				return probeFloat4(op, v)
			}
			return v, op, nil
		}
		switch {
		case v.Int > hi && (op == parser.OpLt || op == parser.OpLe):
			v.Int = hi
			return v, parser.OpLe, nil
		case v.Int < lo && (op == parser.OpGt || op == parser.OpGe):
			v.Int = lo
			return v, parser.OpGe, nil
		case v.Int < lo || v.Int > hi:
			return NullDatum, op, nil
		}
	case KindTime:
		if !col.Type.IsArray {
			return ctx.probeDatetime(col.Type.Name, op, v, e.Pos())
		}
	}
	if (v.Kind == KindNumeric || v.Kind == KindString) && !col.Type.IsArray && isFloat4TypeName(col.Type.Name) &&
		floatAggInput(optimizer.ExprType(e).Name) == isFloat8 {
		return probeFloat4(op, v)
	}
	return v, op, nil
}

// evalProbeBound evaluates e as the value of the index qual `col op e`.
func (ctx *Context) evalProbeBound(col *catalog.Column, op parser.OpCode, e optimizer.Expr, slot SlotView) (Datum, parser.OpCode, error) {
	v, err := evalExprSlot(e, slot, ctx)
	if err != nil || v.IsNull() {
		return v, op, err
	}
	return ctx.probeBound(col, op, v, e)
}

// probeFloat4 is probeBound for a float8 value and a float4 column.
func probeFloat4(op parser.OpCode, v Datum) (Datum, parser.OpCode, error) {
	f, ok := floatAggValue(v, isFloat8)
	if !ok || math.IsNaN(f) {
		return v, op, nil
	}
	near := float32(f)
	if float64(near) != f {
		if op == parser.OpEq {
			return NullDatum, op, nil
		}
		if float64(near) > f {
			near = math.Nextafter32(near, float32(math.Inf(-1)))
		}
		op = betweenValues(op)
	}
	return float4Datum(near), op, nil
}

func float4Datum(f float32) Datum { return floatTextDatum(PGFloatOut(float64(f), 32)) }

// betweenValues is the operator for the greatest value of the column below the
// one that is compared.
func betweenValues(op parser.OpCode) parser.OpCode {
	switch op {
	case parser.OpLt, parser.OpLe:
		return parser.OpLe
	}
	return parser.OpGt
}

// probeDatetime is probeBound for a date or timestamp and a column of any of
// these types. Values of two types are compared as the instants they are in the
// zone of the session.
func (ctx *Context) probeDatetime(colType string, op parser.OpCode, v Datum, pos int) (Datum, parser.OpCode, error) {
	var sub TimeSubtype
	switch catalog.TypeNameToOID(colType) {
	case catalog.OIDDate:
		sub = TimeSubDate
	case catalog.OIDTimestamp:
		sub = TimeSubTimestamp
	case catalog.OIDTimestampTZ:
		sub = TimeSubTimestampTZ
	default:
		return v, op, nil
	}
	if v.TimeSub == sub || v.TimeSub != TimeSubDate && v.TimeSub != TimeSubTimestamp && v.TimeSub != TimeSubTimestampTZ {
		return v, op, nil
	}
	if v.IsTimestampNotFinite() {
		v.TimeSub = sub
		return v, op, nil
	}
	if sub == TimeSubDate {
		return ctx.probeDate(op, v)
	}
	target := "timestamp"
	if sub == TimeSubTimestampTZ {
		target = "timestamptz"
	}
	key, err := evalCast(v, target, pos, ctx)
	if ee, ok := err.(*ExecError); ok && ee.Code == "22008" {
		return beyondTimestamps(v, sub), op, nil
	}
	if err != nil || v.TimeSub != TimeSubTimestampTZ {
		return key, op, err
	}
	// Around a change of the zone's offset the column's order is not that of
	// the instants. The clause is checked again, so the bound can be wider.
	const around = 26 * time.Hour
	zone := timeZoneFromCtx(ctx)
	at, local := v.TimeValue(), key.TimeValue()
	before, after := local.Add(-around), local.Add(around)
	if misc.TimestampToTimestampTZ(before, zone).Equal(at.Add(-around)) && misc.TimestampToTimestampTZ(after, zone).Equal(at.Add(around)) {
		return key, op, nil
	}
	switch op {
	case parser.OpLt, parser.OpLe:
		return NewTimeDatum(after), parser.OpLe, nil
	case parser.OpGt, parser.OpGe:
		return NewTimeDatum(before), parser.OpGe, nil
	}
	return key, op, nil
}

// probeDate is the last date that begins at or before the timestamp or
// timestamptz v.
func (ctx *Context) probeDate(op parser.OpCode, v Datum) (Datum, parser.OpCode, error) {
	at := v.TimeValue()
	local, begin := at, func(d time.Time) time.Time { return d }
	if v.TimeSub == TimeSubTimestampTZ {
		zone := timeZoneFromCtx(ctx)
		local = misc.TimestampTZToTimestamp(at, zone)
		begin = func(d time.Time) time.Time { return misc.TimestampToTimestampTZ(d, zone) }
	}
	y, m, d := local.UTC().Date()
	day := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
	for begin(day).After(at) {
		day = day.AddDate(0, 0, -1)
	}
	if !begin(day).Equal(at) {
		if op == parser.OpEq {
			return NullDatum, op, nil
		}
		op = betweenValues(op)
	}
	key := NewTimeDatum(day)
	key.TimeSub = TimeSubDate
	return key, op, nil
}

// beyondTimestamps is the date or timestamp v, which the type sub cannot hold,
// for a comparison with values of that type: later or earlier than all of them,
// but not infinite.
func beyondTimestamps(v Datum, sub TimeSubtype) Datum {
	if !isFarDateCarrier(v.Int) {
		if v.Int > 0 {
			v.Int = math.MaxInt64 - 1
		} else {
			v.Int = math.MinInt64 + 1
		}
	}
	v.TimeSub = sub
	return v
}
