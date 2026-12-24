package executor

import (
	"math"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// probeValue is probeBound for an equality qual.
func (ctx *Context) probeValue(col *catalog.Column, v Datum, pos int) (Datum, error) {
	v, _, err := ctx.probeBound(col, parser.OpEq, v, pos)
	return v, err
}

// probeBound returns the index qual `col op v` with a value that the column's
// type can hold, because an index key is formed with that type. PG compares an
// index key with a value of another type by the cross-type operators of the
// operator family, so a value out of the range of the column is no error: the
// qual is then true for every value of the column, or for none. The first is
// returned as a comparison with the end of the range, the second as NULL.
func (ctx *Context) probeBound(col *catalog.Column, op parser.OpCode, v Datum, pos int) (Datum, parser.OpCode, error) {
	switch v.Kind {
	case KindInt:
		if col.Type.IsArray {
			return v, op, nil
		}
		lo, hi := int64(math.MinInt32), int64(math.MaxInt32)
		if isInt2Type(col.Type.Name) {
			lo, hi = math.MinInt16, math.MaxInt16
		} else if !isInt4Type(col.Type.Name) {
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
		// A date or a timestamp is compared with a timestamptz in the zone of
		// the session.
		if !col.Type.IsArray && isTimestamptzType(col.Type.Name) &&
			(v.TimeSub == TimeSubDate || v.TimeSub == TimeSubTimestamp) {
			tz, err := evalCast(v, "timestamptz", pos, ctx)
			return tz, op, err
		}
	}
	return v, op, nil
}

// evalProbeBound evaluates e as the value of the index qual `col op e`.
func (ctx *Context) evalProbeBound(col *catalog.Column, op parser.OpCode, e optimizer.Expr, slot SlotView) (Datum, parser.OpCode, error) {
	v, err := evalExprSlot(e, slot, ctx)
	if err != nil || v.IsNull() {
		return v, op, err
	}
	return ctx.probeBound(col, op, v, e.Pos())
}
