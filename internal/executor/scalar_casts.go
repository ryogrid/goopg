package executor

import (
	"time"

	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// intervalToTime is interval_time.
func intervalToTime(d Datum) (Datum, error) {
	if intervalInfinityRank(d) != 0 {
		return NullDatum, &ExecError{Code: "22008", Message: "cannot convert infinite interval to time"}
	}
	const day = 24 * 60 * 60 * 1000000
	micros := d.IntervalMicrosValue() % day
	if micros < 0 {
		micros += day
	}
	return NewTimeOfDayDatum(time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(micros) * time.Microsecond)), nil
}

// charToInt4 is chartoi4 for a "char", which is stored as charout writes it.
func charToInt4(d Datum) Datum {
	s := d.StringValue()
	if b, ok := charTypeParseOctalEscape(s); ok {
		return NewIntDatum(int64(int8(b)))
	}
	if s == "" {
		return NewIntDatum(0)
	}
	return NewIntDatum(int64(int8(s[0])))
}

// castJSONBScalar is jsonb_bool, jsonb_numeric and the others that convert a number. ok
// is false for another target.
func castJSONBScalar(d Datum, target string, pos int, ctx *Context) (out Datum, ok bool, err error) {
	name := map[string]string{"bool": "boolean", "numeric": "numeric", "int2": "smallint", "int4": "integer", "int8": "bigint",
		"float4": "real", "float8": "double precision"}[parsefunc.BuiltinTypeName(target)]
	if name == "" {
		return NullDatum, false, nil
	}
	v, err := parseJSONBText(d.StringValue())
	if err != nil {
		return NullDatum, true, err
	}
	switch {
	case v.kind == jsonbNull:
		return NullDatum, true, nil
	case v.kind == jsonbBool && name == "boolean":
		return NewBoolDatum(v.b), true, nil
	case v.kind == jsonbNumber && name != "boolean":
		n, err := evalCast(NewStringDatum(v.num), "numeric", pos, ctx)
		if err == nil {
			n, err = evalCastTyped(n, target, "numeric", pos, ctx)
		}
		return n, true, err
	}
	kind := [...]string{"null", "boolean", "numeric", "string", "array", "object"}[v.kind]
	return NullDatum, true, &ExecError{Code: "22023", Message: "cannot cast jsonb " + kind + " to type " + name}
}

func int4TypeName(t string) bool { return parsefunc.BuiltinTypeName(t) == "int4" }
