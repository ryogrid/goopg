package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/misc"
)

// evalTimezoneFunc is timezone(), which AT TIME ZONE and AT LOCAL call. The
// value is the last argument; the zone, for AT TIME ZONE, is the first. As in
// PostgreSQL the input type picks the function (M0149-0001h1a75):
//
//	timestamptz → timestamp:   timestamptz_zone / timestamptz_izone
//	timestamp   → timestamptz: timestamp_zone / timestamp_izone
//	timetz      → timetz:      timetz_zone / timetz_izone
//
// (postgres/src/backend/utils/adt/timestamp.c, date.c). A date or an
// unknown-typed literal resolves to timestamptz, as PG's function resolution
// prefers it; a time becomes a timetz in the session zone first.
func evalTimezoneFunc(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) == 0 {
		return NullDatum, nil
	}
	var zoneArg Datum
	atLocal := len(x.Args) == 1
	if !atLocal {
		var err error
		if zoneArg, err = evalExprSlot(x.Args[0], slot, ctx); err != nil {
			return Datum{}, err
		}
	}
	src, err := evalExprSlot(x.Args[len(x.Args)-1], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if src.IsNull() || (!atLocal && zoneArg.IsNull()) {
		return NullDatum, nil
	}
	if src.Kind != KindTime {
		if src.Kind != KindString {
			return src, nil
		}
		if src, err = evalCast(src, "timestamptz", x.Pos(), ctx); err != nil {
			return Datum{}, err
		}
	}
	switch src.TimeSub {
	case TimeSubTime, TimeSubTimeTZ:
		return timetzAtZone(src, zoneArg, atLocal, ctx)
	case TimeSubDate:
		if src, err = evalCast(src, "timestamptz", x.Pos(), ctx); err != nil {
			return Datum{}, err
		}
	}
	withZone := src.IsTimestampTZ()
	if src.IsTimestampNotFinite() {
		return newTimestampDatumFromPGMicros(src.Int, !withZone), nil
	}

	// The interval form: a fixed offset east of UTC, in microseconds.
	if !atLocal && zoneArg.Kind == KindInterval {
		if err := checkIntervalZone(zoneArg); err != nil {
			return Datum{}, err
		}
		east := zoneArg.IntervalMicrosValue() / timeCarrierUnitsPerSecond * timeCarrierUnitsPerSecond
		if withZone {
			return zonedTimestampResult(src.Int+east, false)
		}
		return zonedTimestampResult(src.Int-east, true)
	}

	zone, dynAbbrev := timeZoneFromCtx(ctx), ""
	if !atLocal {
		if zone, dynAbbrev, err = decodeTimezoneName(ctx, zoneArg.StringValue()); err != nil {
			return Datum{}, err
		}
	}
	if withZone {
		// Rotate the instant into the zone and drop the zone: the wall clock there.
		return zonedTimestampResult(timeToCarrier(zoneWallClock(src.TimeValue(), zone, dynAbbrev)), false)
	}
	// Read the wall clock as a local time in the zone.
	return zonedTimestampResult(timeToCarrier(zoneInstant(src.TimeValue(), zone, dynAbbrev)), true)
}

// zonedTimestampResult is the timestamp (or timestamptz) result of a zone
// rotation, with timestamp.c's IS_VALID_TIMESTAMP check.
func zonedTimestampResult(carrier int64, withZone bool) (Datum, error) {
	if !validTimestampCarrier(carrier) {
		return Datum{}, &ExecError{Code: "22008", Message: "timestamp out of range"}
	}
	return newTimestampDatumFromPGMicros(carrier, withZone), nil
}

// timetzAtZone is timetz_zone / timetz_izone (date.c) and, for AT LOCAL,
// timetz_at_local: the same moment expressed with another zone's offset. A
// plain time is first read as a timetz in the session zone, as the implicit
// time → timetz cast does.
func timetzAtZone(src, zoneArg Datum, atLocal bool, ctx *Context) (Datum, error) {
	session := timeZoneFromCtx(ctx)
	var newOffsetSecs int
	if !atLocal && zoneArg.Kind == KindInterval {
		if err := checkIntervalZone(zoneArg); err != nil {
			return Datum{}, err
		}
		newOffsetSecs = int(zoneArg.IntervalMicrosValue() / timeCarrierUnitsPerSecond)
	} else {
		zone := session
		if !atLocal {
			var err error
			if zone, err = lookupTimeZoneName(ctx, zoneArg.StringValue()); err != nil {
				return Datum{}, err
			}
		}
		// A zone's offset is the one in force now, as timetz_zone reads it at
		// the transaction's start.
		_, newOffsetSecs = nowFromCtx(ctx).In(misc.ZoneLocation(zone)).Zone()
	}
	oldOffsetSecs := src.TimeTZOffsetSecs()
	if src.TimeSub == TimeSubTime {
		t := src.TimeValue()
		oldOffsetSecs = misc.TimeTZSessionOffset(session, t.Hour(), t.Minute(), t.Second())
	}
	// The stored clock is LOCAL time: go through UTC to the new offset and
	// wrap into [0, 24h).
	micros := pgTimeMicros(src.TimeValue()) + int64(newOffsetSecs-oldOffsetSecs)*1_000_000
	micros = ((micros % usecsPerDay) + usecsPerDay) % usecsPerDay
	return NewTimeTZDatum(pgTimeFromMicros(micros), newOffsetSecs), nil
}

// checkIntervalZone is the argument check of the *_izone functions: the zone
// must be finite and hold no months or days.
func checkIntervalZone(zone Datum) error {
	if zone.IsIntervalNotFinite() {
		return &ExecError{Code: "22023", Message: fmt.Sprintf(
			"interval time zone %q must be finite", formatInterval(zone.IntervalMonthsValue(), zone.IntervalDaysValue(), zone.IntervalMicrosValue()))}
	}
	if zone.IntervalMonthsValue() != 0 || zone.IntervalDaysValue() != 0 {
		return &ExecError{Code: "22023", Message: fmt.Sprintf(
			"interval time zone %q must not include months or days", formatInterval(zone.IntervalMonthsValue(), zone.IntervalDaysValue(), zone.IntervalMicrosValue()))}
	}
	return nil
}

// deltaUnits is DecodeUnits over deltatktbl (datetime.c): the units a unit
// name stands for. Matching compares the first TOKMAXLEN (10) characters, as
// DecodeUnits' strncmp does. "ago" is in the table but is not a unit.
var deltaUnits = map[string]string{
	"c": "century", "cent": "century", "centuries": "century", "century": "century",
	"d": "day", "day": "day", "days": "day",
	"dec": "decade", "decade": "decade", "decades": "decade", "decs": "decade",
	"h": "hour", "hour": "hour", "hours": "hour", "hr": "hour", "hrs": "hour",
	"m": "minute", "min": "minute", "mins": "minute", "minute": "minute", "minutes": "minute",
	"microsecon": "microseconds", "us": "microseconds", "usec": "microseconds",
	"usecond": "microseconds", "useconds": "microseconds", "usecs": "microseconds",
	"mil": "millennium", "millennia": "millennium", "millennium": "millennium", "mils": "millennium",
	"millisecon": "milliseconds", "ms": "milliseconds", "msec": "milliseconds",
	"msecond": "milliseconds", "mseconds": "milliseconds", "msecs": "milliseconds",
	"mon": "month", "mons": "month", "month": "month", "months": "month",
	"qtr": "quarter", "quarter": "quarter",
	"s": "second", "sec": "second", "second": "second", "seconds": "second", "secs": "second",
	"timezone": "timezone", "timezone_h": "timezone_hour", "timezone_m": "timezone_minute",
	"w": "week", "week": "week", "weeks": "week",
	"y": "year", "year": "year", "years": "year", "yr": "year", "yrs": "year",
}

// decodeTruncUnit is the unit check of timestamp_trunc / timestamptz_trunc: the
// unit date_trunc truncates to, or the error PG raises for a unit it does not
// recognize (22023) or does not truncate to (0A000).
func decodeTruncUnit(units, typeName string) (string, error) {
	low := strings.ToLower(units)
	key := low
	if len(key) > 10 {
		key = key[:10]
	}
	unit, ok := deltaUnits[key]
	if !ok {
		return "", &ExecError{Code: "22023",
			Message: fmt.Sprintf("unit %q not recognized for type %s", low, typeName)}
	}
	switch unit {
	case "timezone", "timezone_hour", "timezone_minute":
		return "", &ExecError{Code: "0A000",
			Message: fmt.Sprintf("unit %q not supported for type %s", low, typeName)}
	}
	return unit, nil
}
