package executor

import (
	"fmt"
	"strings"
)

// datetimeElemName returns goopg's name of a date or time type.
func datetimeElemName(name string) (string, bool) {
	switch name {
	case "date", "time", "timetz", "timestamp", "timestamptz", "interval":
		return name, true
	case "time without time zone":
		return "time", true
	case "time with time zone":
		return "timetz", true
	case "timestamp without time zone":
		return "timestamp", true
	case "timestamp with time zone":
		return "timestamptz", true
	}
	return "", false
}

// timeOfDayText is time_out: the clock, with fractional digits only when present.
func timeOfDayText(d Datum) string {
	if d.Int-timeOfDayBase == usecsPerDay {
		return "24:00:00" // stored as the next midnight
	}
	t := d.TimeValue().UTC()
	text := t.Format("15:04:05")
	if micros := t.Nanosecond() / 1000; micros != 0 {
		text += strings.TrimRight(fmt.Sprintf(".%06d", micros), "0")
	}
	return text
}

// timeTZText is timetz_out: the local clock and its offset from UTC, with minutes
// and seconds only when they are not zero.
func timeTZText(d Datum) string {
	offset := d.TimeTZOffsetSecs()
	sign := "+"
	if offset < 0 {
		sign, offset = "-", -offset
	}
	text := fmt.Sprintf("%s%s%02d", timeOfDayText(d), sign, offset/3600)
	if offset%3600 != 0 {
		text += fmt.Sprintf(":%02d", offset%3600/60)
		if offset%60 != 0 {
			text += fmt.Sprintf(":%02d", offset%60)
		}
	}
	return text
}
