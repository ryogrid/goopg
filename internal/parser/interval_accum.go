package parser

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// M0149-0001h1a79a — overflow-checked interval input.
//
// PostgreSQL's DecodeInterval / DecodeISO8601Interval (datetime.c) accumulate
// an interval into a struct pg_itm_in — years, months and days as int32,
// microseconds as int64 — through the Adjust* helpers, each of which refuses
// an addition or multiplication that overflows (DTERR_FIELD_OVERFLOW, which
// interval_in reports as "interval field value out of range"). Only at the
// end does itmin2interval fold years*12+months into the Interval's int32
// month field, raising "interval out of range" when that overflows. goopg
// accumulated straight into int32 months/days with unchecked arithmetic, so
// `2147483647 years 1 decade` wrapped to 9 years.

// IntervalStatus is the outcome of decoding an interval input string.
type IntervalStatus int

const (
	// IntervalOK: decoded.
	IntervalOK IntervalStatus = iota
	// IntervalBadFormat: DTERR_BAD_FORMAT — 22007 invalid input syntax.
	IntervalBadFormat
	// IntervalFieldOverflow: DTERR_FIELD_OVERFLOW (reported as
	// DTERR_INTERVAL_OVERFLOW) — 22015 interval field value out of range.
	IntervalFieldOverflow
	// IntervalOutOfRange: itmin2interval overflow — 22008 interval out of range.
	IntervalOutOfRange
)

// IntervalInputError is the SQLSTATE and message interval_in raises for a
// failed decode of body (DateTimeParseError for the DTERR codes).
func IntervalInputError(st IntervalStatus, body string) (code, message string) {
	switch st {
	case IntervalFieldOverflow:
		return "22015", fmt.Sprintf("interval field value out of range: %q", body)
	case IntervalOutOfRange:
		return "22008", "interval out of range"
	default:
		return "22007", fmt.Sprintf("invalid input syntax for type interval: \"%s\"", body)
	}
}

// itmAccum is struct pg_itm_in.
type itmAccum struct {
	year, mon, mday int32
	usec            int64
}

func addInt32(dst *int32, v int64) bool {
	r := int64(*dst) + v
	if r > math.MaxInt32 || r < math.MinInt32 {
		return false
	}
	*dst = int32(r)
	return true
}

func addInt64(a, b int64) (int64, bool) {
	s := a + b
	if (a > 0 && b > 0 && s < 0) || (a < 0 && b < 0 && s >= 0) {
		return 0, false
	}
	return s, true
}

// micros is AdjustMicroseconds: val*scale (int64_multiply_add) then the
// fraction (AdjustFractMicroseconds). scale is positive.
func (a *itmAccum) micros(val int64, fval float64, scale int64) bool {
	if val > math.MaxInt64/scale || val < math.MinInt64/scale {
		return false
	}
	s, ok := addInt64(a.usec, val*scale)
	if !ok {
		return false
	}
	a.usec = s
	return a.fractMicros(fval, scale)
}

// fractMicros is AdjustFractMicroseconds.
func (a *itmAccum) fractMicros(frac float64, scale int64) bool {
	s, ok := addInt64(a.usec, intervalFractMicros(frac, scale))
	if !ok {
		return false
	}
	a.usec = s
	return true
}

// fractDays is AdjustFractDays.
func (a *itmAccum) fractDays(frac float64, scale int) bool {
	if frac == 0 {
		return true
	}
	f := frac * float64(scale)
	extra := int64(int32(f))
	if !addInt32(&a.mday, extra) {
		return false
	}
	return a.fractMicros(f-float64(extra), usecsPerDay)
}

// fractYears is AdjustFractYears: rint(frac*scale*12) months.
func (a *itmAccum) fractYears(frac float64, scale int) bool {
	return addInt32(&a.mon, int64(math.RoundToEven(frac*float64(scale)*12)))
}

// days is AdjustDays.
func (a *itmAccum) days(val int64, scale int64) bool {
	if val < math.MinInt32 || val > math.MaxInt32 {
		return false
	}
	p := val * scale
	if p < math.MinInt32 || p > math.MaxInt32 {
		return false
	}
	return addInt32(&a.mday, p)
}

// months is AdjustMonths.
func (a *itmAccum) months(val int64) bool {
	if val < math.MinInt32 || val > math.MaxInt32 {
		return false
	}
	return addInt32(&a.mon, val)
}

// years is AdjustYears.
func (a *itmAccum) years(val int64, scale int64) bool {
	if val < math.MinInt32 || val > math.MaxInt32 {
		return false
	}
	p := val * scale
	if p < math.MinInt32 || p > math.MaxInt32 {
		return false
	}
	return addInt32(&a.year, p)
}

// unit adds `val + fval` of a canonical unit (canonicalIntervalUnit) the way
// DecodeInterval's per-unit switch does. false means overflow.
func (a *itmAccum) unit(val int64, fval float64, unit string) bool {
	switch unit {
	case "microsecond":
		return a.micros(val, fval, 1)
	case "millisecond":
		return a.micros(val, fval, usecsPerMilli)
	case "second":
		return a.micros(val, fval, usecsPerSecond)
	case "minute":
		return a.micros(val, fval, usecsPerMinute)
	case "hour":
		return a.micros(val, fval, usecsPerHour)
	case "day":
		return a.days(val, 1) && a.fractMicros(fval, usecsPerDay)
	case "week":
		return a.days(val, 7) && a.fractDays(fval, 7)
	case "month":
		return a.months(val) && a.fractDays(fval, 30)
	case "year":
		return a.years(val, 1) && a.fractYears(fval, 1)
	case "decade":
		return a.years(val, 10) && a.fractYears(fval, 10)
	case "century":
		return a.years(val, 100) && a.fractYears(fval, 100)
	case "millennium":
		return a.years(val, 1000) && a.fractYears(fval, 1000)
	}
	return false
}

// negate is DecodeInterval's final AGO block; false means overflow.
func (a *itmAccum) negate() bool {
	if a.usec == math.MinInt64 || a.mday == math.MinInt32 || a.mon == math.MinInt32 || a.year == math.MinInt32 {
		return false
	}
	a.usec, a.mday, a.mon, a.year = -a.usec, -a.mday, -a.mon, -a.year
	return true
}

// interval is itmin2interval.
func (a *itmAccum) interval() (months, days int32, micros int64, st IntervalStatus) {
	total := int64(a.year)*12 + int64(a.mon)
	if total > math.MaxInt32 || total < math.MinInt32 {
		return 0, 0, 0, IntervalOutOfRange
	}
	return int32(total), a.mday, a.usec, IntervalOK
}

// integerFieldOverflows reports a numeric interval field whose integer part
// does not fit in int64 — strtoi64's ERANGE, DTERR_FIELD_OVERFLOW.
func integerFieldOverflows(f string) bool {
	s := strings.TrimSpace(f)
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		s = s[:dot]
	}
	if s == "" || s == "+" || s == "-" {
		return false
	}
	body := s
	if body[0] == '+' || body[0] == '-' {
		body = body[1:]
	}
	for i := 0; i < len(body); i++ {
		if !isASCIIDigit(body[i]) {
			return false
		}
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err != nil
}
