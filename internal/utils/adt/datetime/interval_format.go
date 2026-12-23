package datetime

import (
	"math"
	"strconv"
	"strings"
)

// IntervalStyle is a value of the setting of that name.
type IntervalStyle uint8

const (
	IntervalPostgres IntervalStyle = iota
	IntervalPostgresVerbose
	IntervalSQLStandard
	IntervalISO8601
)

// ParseIntervalStyle reads a value of IntervalStyle.
func ParseIntervalStyle(s string) IntervalStyle {
	switch strings.ToLower(s) {
	case "postgres_verbose":
		return IntervalPostgresVerbose
	case "sql_standard":
		return IntervalSQLStandard
	case "iso_8601":
		return IntervalISO8601
	}
	return IntervalPostgres
}

// FormatInterval is interval_out in IntervalStyle postgres, the form values
// have inside the server.
func FormatInterval(months, days int32, micros int64) string {
	return EncodeInterval(months, days, micros, IntervalPostgres)
}

// EncodeInterval is interval_out: the words for the infinite intervals, else
// EncodeInterval of datetime.c. It is in this package because the executor and the decoder of
// logical replication both need it.
func EncodeInterval(months, days int32, micros int64, style IntervalStyle) string {
	if months == math.MaxInt32 && days == math.MaxInt32 && micros == math.MaxInt64 {
		return "infinity"
	}
	if months == math.MinInt32 && days == math.MinInt32 && micros == math.MinInt64 {
		return "-infinity"
	}
	// interval2itm: division truncates, so all parts of a field have its sign.
	const usecsPerSec = 1_000_000
	e := intervalEncoder{
		year: int64(months / 12), mon: int64(months % 12), day: int64(days),
		hour: micros / (3600 * usecsPerSec), min: micros / (60 * usecsPerSec) % 60,
		sec: micros / usecsPerSec % 60, fsec: micros % usecsPerSec,
		buf: make([]byte, 0, 48),
	}
	switch style {
	case IntervalSQLStandard:
		e.sqlStandard()
	case IntervalISO8601:
		e.iso8601()
	case IntervalPostgresVerbose:
		e.verbose()
	default:
		e.postgres()
	}
	return string(e.buf)
}

type intervalEncoder struct {
	year, mon, day, hour, min, sec, fsec int64
	buf                                  []byte
}

func (e *intervalEncoder) hasTime() bool {
	return e.hour != 0 || e.min != 0 || e.sec != 0 || e.fsec != 0
}

func (e *intervalEncoder) int(v int64) { e.buf = strconv.AppendInt(e.buf, v, 10) }

func (e *intervalEncoder) twoDigits(v int64) {
	if v < 10 {
		e.buf = append(e.buf, '0')
	}
	e.int(v)
}

// seconds is AppendSeconds with precision 6.
func (e *intervalEncoder) seconds(fillzeros bool) {
	if fillzeros {
		e.twoDigits(absInt64(e.sec))
	} else {
		e.int(absInt64(e.sec))
	}
	if e.fsec != 0 {
		frac := strconv.FormatInt(1_000_000+absInt64(e.fsec), 10)[1:]
		e.buf = append(e.buf, '.')
		e.buf = append(e.buf, strings.TrimRight(frac, "0")...)
	}
}

// clock writes hours, minutes and seconds without a sign.
func (e *intervalEncoder) clock(padHour bool) {
	if padHour {
		e.twoDigits(absInt64(e.hour))
	} else {
		e.int(absInt64(e.hour))
	}
	e.buf = append(e.buf, ':')
	e.twoDigits(absInt64(e.min))
	e.buf = append(e.buf, ':')
	e.seconds(true)
}

func (e *intervalEncoder) sqlStandard() {
	fields := [...]int64{e.year, e.mon, e.day, e.hour, e.min, e.sec, e.fsec}
	negative, positive := false, false
	for _, f := range fields {
		negative = negative || f < 0
		positive = positive || f > 0
	}
	yearMonth, dayTime := e.year != 0 || e.mon != 0, e.day != 0 || e.hasTime()
	switch {
	case !negative && !positive:
		e.buf = append(e.buf, '0')
	case negative && positive || yearMonth && dayTime:
		// The standard has no such value: every part gets its sign.
		sign := func(neg bool) {
			if neg {
				e.buf = append(e.buf, '-')
			} else {
				e.buf = append(e.buf, '+')
			}
		}
		sign(e.year < 0 || e.mon < 0)
		e.int(absInt64(e.year))
		e.buf = append(e.buf, '-')
		e.int(absInt64(e.mon))
		e.buf = append(e.buf, ' ')
		sign(e.day < 0)
		e.int(absInt64(e.day))
		e.buf = append(e.buf, ' ')
		sign(e.hour < 0 || e.min < 0 || e.sec < 0 || e.fsec < 0)
		e.clock(false)
	default:
		if negative {
			e.buf = append(e.buf, '-')
		}
		if yearMonth {
			e.int(absInt64(e.year))
			e.buf = append(e.buf, '-')
			e.int(absInt64(e.mon))
			return
		}
		if e.day != 0 {
			e.int(absInt64(e.day))
			e.buf = append(e.buf, ' ')
		}
		e.clock(false)
	}
}

func (e *intervalEncoder) iso8601() {
	if e.year == 0 && e.mon == 0 && e.day == 0 && !e.hasTime() {
		e.buf = append(e.buf, "PT0S"...)
		return
	}
	part := func(v int64, unit byte) { // AddISO8601IntPart
		if v != 0 {
			e.int(v)
			e.buf = append(e.buf, unit)
		}
	}
	e.buf = append(e.buf, 'P')
	part(e.year, 'Y')
	part(e.mon, 'M')
	part(e.day, 'D')
	if e.hasTime() {
		e.buf = append(e.buf, 'T')
	}
	part(e.hour, 'H')
	part(e.min, 'M')
	if e.sec != 0 || e.fsec != 0 {
		if e.sec < 0 || e.fsec < 0 {
			e.buf = append(e.buf, '-')
		}
		e.seconds(false)
		e.buf = append(e.buf, 'S')
	}
}

func (e *intervalEncoder) postgres() {
	zero, before := true, false
	part := func(v int64, unit string) { // AddPostgresIntPart
		if v == 0 {
			return
		}
		if !zero {
			e.buf = append(e.buf, ' ')
		}
		if before && v > 0 {
			e.buf = append(e.buf, '+')
		}
		e.int(v)
		e.buf = append(e.buf, ' ')
		e.buf = append(e.buf, unit...)
		if v != 1 {
			e.buf = append(e.buf, 's')
		}
		before = v < 0 // for the next part only
		zero = false
	}
	part(e.year, "year")
	part(e.mon, "mon")
	part(e.day, "day")
	if !zero && !e.hasTime() {
		return
	}
	if !zero {
		e.buf = append(e.buf, ' ')
	}
	if e.hour < 0 || e.min < 0 || e.sec < 0 || e.fsec < 0 {
		e.buf = append(e.buf, '-')
	} else if before {
		e.buf = append(e.buf, '+')
	}
	e.clock(true)
}

func (e *intervalEncoder) verbose() {
	zero, before := true, false
	part := func(v int64, unit string) { // AddVerboseIntPart
		if v == 0 {
			return
		}
		if zero {
			before = v < 0
			v = absInt64(v)
		} else if before {
			v = -v
		}
		e.buf = append(e.buf, ' ')
		e.int(v)
		e.buf = append(e.buf, ' ')
		e.buf = append(e.buf, unit...)
		if v != 1 {
			e.buf = append(e.buf, 's')
		}
		zero = false
	}
	e.buf = append(e.buf, '@')
	part(e.year, "year")
	part(e.mon, "mon")
	part(e.day, "day")
	part(e.hour, "hour")
	part(e.min, "min")
	if e.sec != 0 || e.fsec != 0 {
		e.buf = append(e.buf, ' ')
		if e.sec < 0 || e.fsec < 0 {
			if zero {
				before = true
			} else if !before {
				e.buf = append(e.buf, '-')
			}
		} else if before {
			e.buf = append(e.buf, '-')
		}
		e.seconds(false)
		e.buf = append(e.buf, " sec"...)
		if absInt64(e.sec) != 1 || e.fsec != 0 {
			e.buf = append(e.buf, 's')
		}
		zero = false
	}
	if zero {
		e.buf = append(e.buf, " 0"...)
	}
	if before {
		e.buf = append(e.buf, " ago"...)
	}
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
