package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"

)

// goopg carries an array value as its text form, so array_in's work for date and
// time elements has to happen on that text: each element goes through the element
// type's input function and comes back in the type's output form. Left alone, an
// element keeps the spelling it was written in, and a later comparison reads it
// without the session time zone.

// datetimeArrayElem returns the element type of a date or time array type name.
func datetimeArrayElem(targetType string) (string, bool) {
	name, isArray := strings.CutSuffix(strings.ToLower(strings.TrimSpace(targetType)), "[]")
	if !isArray {
		return "", false
	}
	return datetimeElemName(name)
}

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

// normalizeDatetimeArray is array_in for a date or time element type.
func normalizeDatetimeArray(text, elem string, pos int, ctx *Context) (string, error) {
	a, err := readArray(text, ',')
	if err != nil {
		ee := err.(*ExecError)
		ee.Pos = pos
		return "", ee
	}
	return a.mapElems(',', func(e textArrayElem) (string, bool, error) {
		v, err := evalCast(NewStringDatum(e.Text), elem, pos, ctx)
		if err != nil {
			return "", false, err
		}
		return fieldText(ctx, catalog.Type{Name: elem}, v), true, nil
	})
}
