package executor

import (
	"strings"
	"time"

	"github.com/goopg/goopg/internal/optimizer"
)

// voidDatum is PG_RETURN_VOID, which is not NULL. void_out writes nothing.
var voidDatum = NewStringDatum("")

// returnsVoid reports whether the built-in call x, which gave NULL, stands for a function
// that returns void. A strict one gives NULL for a NULL argument.
func returnsVoid(x *optimizer.FuncCall, slot SlotView, ctx *Context) (bool, error) {
	if x.RoutineOID != 0 {
		return false, nil
	}
	name := strings.TrimPrefix(x.Name, "pg_catalog.")
	// ExprType is slow for the many NULLs of other functions.
	if !strings.HasPrefix(name, "pg_") && !strings.HasPrefix(name, "injection_") {
		switch name {
		case "setseed", "lo_put", "brin_desummarize_range", "bt_index_check", "bt_index_parent_check":
		default:
			return false, nil
		}
	}
	if x.ResultType != "void" && optimizer.ExprType(x).Name != "void" {
		return false, nil
	}
	switch name {
	case "pg_notify", "pg_clear_attribute_stats", "pg_clear_relation_stats", "pg_stat_reset_replication_slot",
		"pg_stat_reset_shared", "pg_stat_reset_slru", "pg_stat_reset_subscription_stats":
		return true, nil // not strict
	}
	for _, a := range x.Args {
		for {
			c, ok := a.(*optimizer.CastExpr)
			if !ok {
				break
			}
			a = c.Operand
		}
		switch a.(type) {
		case *optimizer.NullConst, *optimizer.ParamRef, *optimizer.ColumnRef: // others may not be evaluated twice
			if d, err := evalExprSlot(a, slot, ctx); err != nil || d.IsNull() {
				return false, err
			}
		}
	}
	return true, nil
}

// sleepUntil is pg_sleep_for(interval) and pg_sleep_until(timestamptz).
func sleepUntil(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	v, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil || v.IsNull() {
		return NullDatum, err
	}
	now, typ := time.Now(), "timestamptz"
	interval := strings.HasSuffix(x.Name, "pg_sleep_for")
	if interval {
		typ = "interval"
	}
	if v, err = evalCast(v, typ, x.Pos(), ctx); err != nil {
		return NullDatum, err
	}
	if interval {
		if v, err = addTimeInterval(NewTimestampTZDatum(now), v, false, 0, ctx); err != nil {
			return NullDatum, err
		}
	}
	return sleepFor(v.TimeValue().Sub(now), ctx)
}
