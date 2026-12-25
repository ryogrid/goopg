package executor

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
	"github.com/goopg/goopg/internal/utils/misc"
)

// This file ports to_timestamp and to_date: parse_format, DCH_from_char and
// do_to_timestamp in postgres/src/backend/utils/adt/formatting.c. The names of months
// and days are the English ones, also with TM.

type dchNodeType int

const (
	dchAction dchNodeType = iota
	dchSpace
	dchSeparator
	dchChar
)

// dchNode is FormatNode. text is the pattern as written, or the literal character.
type dchNode struct {
	typ    dchNodeType
	id     string
	text   string
	suffix dchSuffix
}

var (
	dchFormats     sync.Map // string -> []dchNode
	dchFormatCount atomic.Int32
)

const dchFormatsKept = 256

// parseDCHFormat is parse_format for a date/time template.
func parseDCHFormat(format string) []dchNode {
	if v, ok := dchFormats.Load(format); ok {
		return v.([]dchNode)
	}
	var nodes []dchNode
	char := func(i int) string {
		_, n := utf8.DecodeRuneInString(format[i:])
		return format[i : i+n]
	}
next:
	for i := 0; i < len(format); {
		var s dchSuffix
		switch rest := format[i:]; {
		case strings.HasPrefix(rest, "FM"), strings.HasPrefix(rest, "fm"):
			s.fm = true
			i += 2
		case strings.HasPrefix(rest, "TM"), strings.HasPrefix(rest, "tm"):
			s.tm = true
			i += 2
		}
		for _, k := range dchKeywords {
			if !strings.HasPrefix(format[i:], k.text) {
				continue
			}
			i += len(k.text)
			switch rest := format[i:]; {
			case strings.HasPrefix(rest, "TH"):
				s.thUpper = true
				i += 2
			case strings.HasPrefix(rest, "th"):
				s.thLower = true
				i += 2
			case strings.HasPrefix(rest, "SP"):
				i += 2
			}
			nodes = append(nodes, dchNode{typ: dchAction, id: k.id, text: k.text, suffix: s})
			continue next
		}
		if i >= len(format) {
			break
		}
		if format[i] == '"' {
			for i++; i < len(format); {
				if format[i] == '"' {
					i++
					break
				}
				if format[i] == '\\' && i+1 < len(format) {
					i++
				}
				c := char(i)
				nodes = append(nodes, dchNode{typ: dchChar, text: c})
				i += len(c)
			}
			continue
		}
		// Outside quotes a backslash is special only before a double quote.
		if format[i] == '\\' && i+1 < len(format) && format[i+1] == '"' {
			i++
		}
		n := dchNode{typ: dchChar, text: char(i)}
		if dchIsSeparator(format[i]) {
			n.typ = dchSeparator
		} else if dchIsSpace(format[i]) {
			n.typ = dchSpace
		}
		nodes = append(nodes, n)
		i += len(n.text)
	}
	if dchFormatCount.Load() < dchFormatsKept {
		if _, had := dchFormats.LoadOrStore(format, nodes); !had {
			dchFormatCount.Add(1)
		}
	}
	return nodes
}

func dchIsSpace(c byte) bool { return c == ' ' || c >= '\t' && c <= '\r' }

func dchIsDigit(c byte) bool { return c >= '0' && c <= '9' }

func dchIsAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// dchIsSeparator is is_separator_char.
func dchIsSeparator(c byte) bool {
	return c > 0x20 && c < 0x7f && !dchIsAlpha(c) && !dchIsDigit(c)
}

// Date conventions (FromCharDateMode).
const (
	dchModeNone = iota
	dchModeGregorian
	dchModeISOWeek
)

func dchDateMode(id string) int {
	switch strings.ToUpper(id) {
	case "DDD", "DD", "D", "MM", "MONTH", "MON", "RM", "W", "WW", "Y_YYY", "YYYY", "YYY", "YY", "Y":
		return dchModeGregorian
	case "IDDD", "ID", "IW", "IYYY", "IYY", "IY", "I":
		return dchModeISOWeek
	}
	return dchModeNone
}

// dchIsDigitField is KeyWord.is_digit.
func dchIsDigitField(id string) bool {
	switch strings.ToUpper(id) {
	case "A_D", "A_M", "AD", "AM", "B_C", "BC", "DAY", "DY", "FX", "MONTH", "MON", "OF", "P_M", "PM", "RM", "TZH", "TZ":
		return false
	}
	return true
}

// tmFromChar is TmFromChar.
type tmFromChar struct {
	mode                                     int
	hh, pm, mi, ss, ssss, d, dd, ddd, mm, ms int
	year, bc, ww, w, cc, j, us, yysz         int
	clock12, hasTZ                           bool
	tzsign, tzh, tzm, ff, zoneEast           int
	dynZone                                  string // of abbrev, whose offset depends on the time
	abbrev                                   string
}

type dchParser struct {
	ctx *Context
	in  string // what is left
	out tmFromChar
}

func dchError(message, detail, hint string) error {
	return &ExecError{Code: "22007", Message: message, Detail: detail, Hint: hint}
}

func dchFieldOverflow(text string) error {
	return &ExecError{Code: "22008", Message: `date/time field value out of range: "` + text + `"`}
}

// setInt is from_char_set_int.
func (p *dchParser) setInt(dest *int, value int, n *dchNode) error {
	if *dest != 0 && *dest != value {
		return dchError(`conflicting values for "`+n.text+`" field in formatting string`,
			"This value contradicts a previous setting for the same field type.", "")
	}
	*dest = value
	return nil
}

// strtol reads a number as the C function does. used is 0 without digits.
func strtol(s string) (value int64, used int, overflow bool) {
	i := 0
	for i < len(s) && dchIsSpace(s[i]) {
		i++
	}
	start := i
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := i
	for i < len(s) && dchIsDigit(s[i]) {
		i++
	}
	if i == digits {
		return 0, 0, false
	}
	value, err := strconv.ParseInt(s[start:i], 10, 64)
	return value, i, err != nil
}

// nextIsSeparator is is_next_separator.
func nextIsSeparator(nodes []dchNode, i int) bool {
	if nodes[i].suffix.thUpper || nodes[i].suffix.thLower || i+1 == len(nodes) {
		return true
	}
	next := nodes[i+1]
	if next.typ == dchAction {
		return !dchIsDigitField(next.id)
	}
	return len(next.text) != 1 || !dchIsDigit(next.text[0])
}

// parseInt is from_char_parse_int_len: it returns the number of characters read. A nil
// dest discards the value.
func (p *dchParser) parseInt(dest *int, width int, nodes []dchNode, i int) (int, error) {
	n, init := &nodes[i], p.in
	rest := strings.TrimLeft(init, " \t\n\v\f\r")
	field := rest[:min(width, len(rest))]
	var value int64
	var overflow bool
	if n.suffix.fm || nextIsSeparator(nodes, i) {
		var used int
		value, used, overflow = strtol(init)
		p.in = init[used:]
	} else {
		const hint = `If your source string is not fixed-width, try using the "FM" modifier.`
		if len(rest) < width {
			return 0, dchError(`source string too short for "`+n.text+`" formatting field`,
				fmt.Sprintf("Field requires %d characters, but only %d remain.", width, len(rest)), hint)
		}
		var used int
		value, used, overflow = strtol(field)
		if used > 0 && used < width {
			return 0, dchError(`invalid value "`+field+`" for "`+n.text+`"`,
				fmt.Sprintf("Field requires %d characters, but only %d could be parsed.", width, used), hint)
		}
		p.in = rest[used:]
	}
	if len(p.in) == len(init) {
		return 0, dchError(`invalid value "`+field+`" for "`+n.text+`"`, "Value must be an integer.", "")
	}
	if overflow || value < math.MinInt32 || value > math.MaxInt32 {
		return 0, &ExecError{Code: "22008", Message: `value for "` + n.text + `" in source string is out of range`,
			Detail: fmt.Sprintf("Value must be in the range %d to %d.", math.MinInt32, math.MaxInt32)}
	}
	if dest != nil {
		if err := p.setInt(dest, int(value), n); err != nil {
			return 0, err
		}
	}
	return len(init) - len(p.in), nil
}

var (
	dchAmPm         = []string{"am", "pm"}
	dchAmPmLong     = []string{"a.m.", "p.m."}
	dchAdBc         = []string{"ad", "bc"}
	dchAdBcLong     = []string{"a.d.", "b.c."}
	dchRomanReverse = []string{"xii", "xi", "x", "ix", "viii", "vii", "vi", "v", "iv", "iii", "ii", "i"}
)

// search is from_char_seq_search: the index of the entry, of which short characters
// count (0: all), that the input starts with.
func (p *dchParser) search(array []string, short int, n *dchNode) (int, error) {
	for i, entry := range array {
		if short > 0 {
			entry = entry[:short]
		}
		if len(p.in) >= len(entry) && asciiEqualFold(p.in[:len(entry)], entry) {
			p.in = p.in[len(entry):]
			return i, nil
		}
	}
	word := p.in
	if i := strings.IndexAny(word, " \t\n\v\f\r"); i >= 0 {
		word = word[:i]
	}
	return 0, dchError(`invalid value "`+word+`" for "`+n.text+`"`, "The given value did not match any of the allowed values for this field.", "")
}

func asciiEqualFold(a, b string) bool {
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

func (p *dchParser) skipChar() {
	_, n := utf8.DecodeRuneInString(p.in)
	p.in = p.in[n:]
}

func adjustPartialYear(year int) int {
	switch {
	case year < 70:
		return year + 2000
	case year < 100:
		return year + 1900
	case year < 520:
		return year + 2000
	case year < 1000:
		return year + 1000
	}
	return year
}

// parse is DCH_from_char.
func (p *dchParser) parse(nodes []dchNode) error {
	source := p.in
	last := func() byte { return source[len(source)-len(p.in)-1] } // the character before p.in
	fx, extra := false, 0
	skipSpace := func() {
		for p.in != "" && dchIsSpace(p.in[0]) {
			p.in = p.in[1:]
			extra++
		}
	}
	for i := 0; i < len(nodes) && p.in != ""; i++ {
		n := &nodes[i]
		if !fx && n.id != "FX" && (n.typ == dchAction || i == 0) {
			skipSpace()
		}
		// The input may have ended with those spaces: C reads the NUL then.
		switch n.typ {
		case dchSpace, dchSeparator:
			if fx {
				p.skipChar()
				continue
			}
			extra--
			if p.in != "" && (dchIsSpace(p.in[0]) || dchIsSeparator(p.in[0])) {
				p.in = p.in[1:]
				extra++
			}
			continue
		case dchChar:
			if !fx && extra > 0 {
				extra--
			} else {
				p.skipChar()
			}
			continue
		}
		if mode := dchDateMode(n.id); mode != dchModeNone {
			if p.out.mode == dchModeNone {
				p.out.mode = mode
			} else if p.out.mode != mode {
				return dchError("invalid combination of date conventions", "",
					"Do not mix Gregorian and ISO week date conventions in a formatting template.")
			}
		}
		if n.id == "FX" {
			fx = true
			continue
		}
		if err := p.field(nodes, i, extra, last); err != nil {
			return err
		}
		if !fx {
			extra = 0
			skipSpace()
		}
	}
	return nil
}

// field reads one template pattern.
func (p *dchParser) field(nodes []dchNode, i, extra int, last func() byte) error {
	n, out := &nodes[i], &p.out
	number := func(dest *int, width int) (int, error) {
		used, err := p.parseInt(dest, width, nodes, i)
		if err == nil && (n.suffix.thUpper || n.suffix.thLower) {
			p.skipChar()
			p.skipChar()
		}
		return used, err
	}
	year := func(width int) error {
		used, err := number(&out.year, width)
		if err == nil && width < 4 && used < 4 {
			out.year = adjustPartialYear(out.year)
		}
		out.yysz = width
		return err
	}
	sign := func() {
		out.tzsign = 1
		switch {
		case p.in != "" && (p.in[0] == '+' || p.in[0] == '-' || p.in[0] == ' '):
			if p.in[0] == '-' {
				out.tzsign = -1
			}
			p.in = p.in[1:]
		case extra > 0 && last() == '-':
			out.tzsign = -1 // a minus that was skipped as a separator
		}
	}
	choice := func(array []string, short int, dest *int, value func(int) int) error {
		k, err := p.search(array, short, n)
		if err != nil {
			return err
		}
		return p.setInt(dest, value(k), n)
	}
	same := func(k int) int { return k }
	next := func(k int) int { return k + 1 }

	var err error
	switch id := strings.ToUpper(n.id); id {
	case "A_M", "P_M":
		err = choice(dchAmPmLong, 0, &out.pm, same)
		out.clock12 = true
	case "AM", "PM":
		err = choice(dchAmPm, 0, &out.pm, same)
		out.clock12 = true
	case "HH", "HH12":
		_, err = number(&out.hh, 2)
		out.clock12 = true
	case "HH24":
		_, err = number(&out.hh, 2)
	case "MI":
		_, err = number(&out.mi, 2)
	case "SS":
		_, err = number(&out.ss, 2)
	case "MS":
		var used int
		if used, err = number(&out.ms, 3); err == nil && used < 3 {
			out.ms *= [...]int{1, 100, 10}[used]
		}
	case "US", "FF1", "FF2", "FF3", "FF4", "FF5", "FF6":
		width := 6
		if id != "US" {
			width = int(id[2] - '0')
			out.ff = width
		}
		var used int
		if used, err = number(&out.us, width); err == nil && used < 6 {
			out.us *= [...]int{1, 100000, 10000, 1000, 100, 10}[used]
		}
	case "SSSS":
		_, err = number(&out.ssss, len(n.text))
	case "TZ", "OF":
		if id == "TZ" {
			if used, east, dynZone, ok := decodeAbbrevPrefix(p.ctx, p.in); ok {
				out.hasTZ, out.zoneEast, out.dynZone, out.abbrev, out.tzsign = true, east, dynZone, p.in[:used], 0
				p.in = p.in[used:]
				return nil
			}
			if p.in != "" && dchIsAlpha(p.in[0]) {
				return dchError(`invalid value "`+p.in+`" for "`+n.text+`"`, "Time zone abbreviation is not recognized.", "")
			}
		}
		sign()
		if _, err = p.parseInt(&out.tzh, 2, nodes, i); err == nil && strings.HasPrefix(p.in, ":") {
			p.in = p.in[1:]
			_, err = p.parseInt(&out.tzm, 2, nodes, i)
		}
	case "TZH":
		sign()
		_, err = p.parseInt(&out.tzh, 2, nodes, i)
	case "TZM":
		if out.tzsign == 0 {
			out.tzsign = 1
		}
		_, err = p.parseInt(&out.tzm, 2, nodes, i)
	case "A_D", "B_C":
		err = choice(dchAdBcLong, 0, &out.bc, same)
	case "AD", "BC":
		err = choice(dchAdBc, 0, &out.bc, same)
	case "MONTH":
		err = choice(dchMonths[:], 0, &out.mm, next)
	case "MON":
		err = choice(dchMonths[:], 3, &out.mm, next)
	case "MM":
		_, err = number(&out.mm, 2)
	case "DAY":
		err = choice(dchDays[:], 0, &out.d, same)
		out.d++
	case "DY":
		err = choice(dchDays[:], 3, &out.d, same)
		out.d++
	case "DDD", "IDDD":
		_, err = number(&out.ddd, 3)
	case "DD":
		_, err = number(&out.dd, 2)
	case "D":
		_, err = number(&out.d, 1)
	case "ID":
		_, err = number(&out.d, 1)
		// Shift numbering to match Gregorian where Sunday = 1.
		if out.d++; out.d > 7 {
			out.d = 1
		}
	case "WW", "IW":
		_, err = number(&out.ww, 2)
	case "Q":
		_, err = number(nil, 1) // ignored
	case "CC":
		_, err = number(&out.cc, 2)
	case "Y_YYY":
		thousands, used, over1 := strtol(p.in)
		rest := p.in[used:]
		if used == 0 || rest == "" || rest[0] != ',' {
			return dchError(`invalid value "`+p.in+`" for "Y,YYY"`, "", "")
		}
		rest = strings.TrimLeft(rest[1:], " \t\n\v\f\r")
		years, used2, _ := strtol(rest[:min(3, len(rest))])
		if used2 == 0 {
			return dchError(`invalid value "`+p.in+`" for "Y,YYY"`, "", "")
		}
		total := thousands*1000 + years
		if over1 || thousands != int64(int32(thousands)) || total != int64(int32(total)) {
			return &ExecError{Code: "22008", Message: `value for "Y,YYY" in source string is out of range`}
		}
		if err = p.setInt(&out.year, int(total), n); err != nil {
			return err
		}
		out.yysz = 4
		p.in = rest[used2:]
		if n.suffix.thUpper || n.suffix.thLower {
			p.skipChar()
			p.skipChar()
		}
	case "YYYY", "IYYY":
		err = year(4)
	case "YYY", "IYY":
		err = year(3)
	case "YY", "IY":
		err = year(2)
	case "Y", "I":
		err = year(1)
	case "RM":
		err = choice(dchRomanReverse, 0, &out.mm, func(k int) int { return 12 - k })
	case "W":
		_, err = number(&out.w, 1)
	case "J":
		_, err = number(&out.j, 1)
	}
	return err
}

// decodeAbbrevPrefix is DecodeTimezoneAbbrevPrefix: the longest start of s that is an
// abbreviation in the session zone or in timezone_abbreviations. dynZone is set if the
// offset depends on the time.
func decodeAbbrevPrefix(ctx *Context, s string) (used, east int, dynZone string, ok bool) {
	const tokMaxLen = 10
	for used < len(s) && used < tokMaxLen && dchIsAlpha(s[used]) {
		used++
	}
	session := timeZoneFromCtx(ctx)
	for ; used > 0; used-- {
		if east, fixed, ok := datetime.AbbrevInZone(s[:used], misc.SessionLocation(session)); ok {
			if !fixed {
				return used, 0, session, true
			}
			return used, east, "", true
		}
		if east, zone, ok := datetime.ZoneAbbrev(abbrevSetFromCtx(ctx), s[:used]); ok {
			if zone == "" {
				return used, east, "", true
			}
			if canonical, ok := misc.CanonicalZoneName(zone); ok {
				return used, 0, canonical, true
			}
		}
	}
	return 0, 0, "", false
}

// fromChar is the result of do_to_timestamp.
type fromChar struct {
	year, month, day, hour, minute, second, micros int
	hasTZ                                          bool
	east                                           int
	dynZone, abbrev                                string
	precision                                      int
}

func (f fromChar) wall() time.Time {
	return time.Date(f.year, time.Month(f.month), f.day, f.hour, f.minute, f.second, f.micros*1000, time.UTC)
}

// parseFromChar is do_to_timestamp.
func parseFromChar(ctx *Context, text, format string) (fromChar, error) {
	p := &dchParser{ctx: ctx, in: text}
	r := fromChar{month: 1, day: 1}
	if err := p.parse(parseDCHFormat(format)); err != nil {
		return r, err
	}
	t := &p.out
	overflow := dchFieldOverflow(text)
	fits := func(v int) bool { return v == int(int32(v)) }

	if t.ssss != 0 {
		r.hour, r.minute, r.second = t.ssss/3600, t.ssss%3600/60, t.ssss%60
	}
	if t.ss != 0 {
		r.second = t.ss
	}
	if t.mi != 0 {
		r.minute = t.mi
	}
	if t.hh != 0 {
		r.hour = t.hh
	}
	if t.clock12 {
		if r.hour < 1 || r.hour > 12 {
			return r, dchError(fmt.Sprintf(`hour "%d" is invalid for the 12-hour clock`, r.hour), "",
				"Use the 24-hour clock, or give an hour between 1 and 12.")
		}
		if t.pm != 0 && r.hour < 12 {
			r.hour += 12
		} else if t.pm == 0 && r.hour == 12 {
			r.hour = 0
		}
	}

	hasMonth, hasDay := false, false
	fullDate := func(jday int) {
		r.year, r.month, r.day = datetime.J2Date(jday)
		hasMonth, hasDay = true, true
	}
	switch {
	case t.year != 0 && t.cc != 0 && t.yysz <= 2:
		// The year gives the last two digits in the century: the 21st runs from 2001
		// to 2100, the 6th BC from 600 BC to 501 BC.
		if t.bc != 0 {
			t.cc = -t.cc
		}
		if y := t.year % 100; y == 0 {
			r.year = t.cc * 100
			if t.cc < 0 {
				r.year++
			}
		} else if t.cc >= 0 {
			r.year = y + (t.cc-1)*100
		} else {
			r.year = (t.cc+1)*100 - y + 1
		}
	case t.year != 0:
		r.year = t.year
		if t.bc != 0 {
			r.year = -r.year
		}
		if r.year < 0 {
			r.year++
		}
	case t.cc != 0:
		// The first year of the century.
		if t.bc != 0 {
			t.cc = -t.cc
		}
		if t.cc >= 0 {
			r.year = (t.cc-1)*100 + 1
		} else {
			r.year = t.cc*100 + 1
		}
	}
	if !fits(r.year) {
		return r, overflow
	}
	if t.j != 0 {
		fullDate(t.j)
	}
	if t.ww != 0 {
		if t.mode == dchModeISOWeek {
			jday := dchISOWeekStart(r.year) + (t.ww-1)*7
			if t.d > 1 {
				jday += t.d - 2
			} else if t.d == 1 {
				jday += 6
			}
			fullDate(jday)
		} else if t.ddd = (t.ww-1)*7 + 1; !fits(t.ddd) {
			return r, overflow
		}
	}
	if t.w != 0 {
		if t.dd = (t.w-1)*7 + 1; !fits(t.dd) {
			return r, overflow
		}
	}
	if t.dd != 0 {
		r.day, hasDay = t.dd, true
	}
	if t.mm != 0 {
		r.month, hasMonth = t.mm, true
	}
	if t.ddd != 0 && (r.month <= 1 || r.day <= 1) {
		if r.year == 0 && t.bc == 0 {
			return r, dchError("cannot calculate day of year without year information", "", "")
		}
		if t.mode == dchModeISOWeek {
			fullDate(dchISOWeekStart(r.year) - 1 + t.ddd)
		} else {
			month, before := 1, 0
			for ; month <= 12; month++ {
				if n := dchDaysInMonth(r.year, month); t.ddd > before+n {
					before += n
					continue
				}
				break
			}
			if r.month <= 1 {
				r.month = month
			}
			if r.day <= 1 {
				r.day = t.ddd - before
			}
			hasMonth, hasDay = true, true
		}
	}
	r.micros = t.ms*1000 + t.us
	r.precision = t.ff

	// ValidateDate. The year is astronomical already.
	hasYear := t.year != 0 || t.cc != 0 || t.j != 0 || t.ww != 0 && t.mode == dchModeISOWeek
	if hasMonth && (r.month < 1 || r.month > 12) || hasDay && (r.day < 1 || r.day > 31) ||
		hasYear && hasMonth && hasDay && r.day > dchDaysInMonth(r.year, r.month) {
		return r, overflow
	}
	if r.hour < 0 || r.hour >= 24 || r.minute < 0 || r.minute >= 60 || r.second < 0 || r.second >= 60 ||
		r.micros < 0 || r.micros >= 1000000 {
		return r, overflow
	}
	if t.tzsign != 0 {
		const maxTZDispHour = 15
		if t.tzh < 0 || t.tzh > maxTZDispHour || t.tzm < 0 || t.tzm >= 60 {
			return r, &ExecError{Code: "22009", Message: `time zone displacement out of range: "` + text + `"`}
		}
		r.hasTZ, r.east = true, t.tzsign*(t.tzh*60+t.tzm)*60
	} else if t.hasTZ {
		r.hasTZ, r.east, r.dynZone, r.abbrev = true, t.zoneEast, t.dynZone, t.abbrev
	}
	return r, nil
}

func dchDaysInMonth(year, month int) int {
	switch month {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	}
	return 31
}

// fromCharArgs evaluates the two arguments; ok is false if one is NULL.
func fromCharArgs(x *optimizer.FuncCall, slot SlotView, ctx *Context) (text, format string, ok bool, err error) {
	var out [2]string
	for i := range out {
		v, err := evalExprSlot(x.Args[i], slot, ctx)
		if err != nil || v.IsNull() {
			return "", "", false, err
		}
		out[i] = v.StringValue()
	}
	return out[0], out[1], true, nil
}

// evalToTimestamp is to_timestamp(text, text) and to_timestamp(float8).
func evalToTimestamp(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) == 1 {
		return evalFloat8Timestamptz(x, slot, ctx)
	}
	text, format, ok, err := fromCharArgs(x, slot, ctx)
	if err != nil || !ok {
		return NullDatum, err
	}
	r, err := parseFromChar(ctx, text, format)
	if err != nil {
		return Datum{}, err
	}
	outOfRange := &ExecError{Code: "22008", Message: "timestamp out of range"}
	if r.year < -4714 || r.year > 294277 {
		return Datum{}, outOfRange
	}
	var at time.Time
	switch {
	case r.dynZone != "":
		at = zoneInstant(r.wall(), r.dynZone, r.abbrev)
	case r.hasTZ:
		at = r.wall().Add(-time.Duration(r.east) * time.Second)
	default:
		at = misc.TimestampToTimestampTZ(r.wall(), timeZoneFromCtx(ctx))
	}
	micros := at.UnixMicro() - pgEpochUnixSeconds*1000000
	if micros < pgTimestampMin || micros >= pgTimestampEnd {
		return Datum{}, outOfRange
	}
	if r.precision != 0 {
		micros = datetime.AdjustTimestampForTypmod(micros, int32(r.precision))
	}
	return Datum{Kind: KindTime, Int: micros, TimeSub: TimeSubTimestampTZ}, nil
}

// evalToDate is to_date.
func evalToDate(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	text, format, ok, err := fromCharArgs(x, slot, ctx)
	if err != nil || !ok {
		return NullDatum, err
	}
	r, err := parseFromChar(ctx, text, format)
	if err != nil {
		return Datum{}, err
	}
	if r.year >= -4713 && r.year < 5874898 {
		if d, ok := newDateDatumFromPGDays(int32(date2j(r.year, r.month, r.day) - 2451545)); ok {
			return d, nil
		}
	}
	return Datum{}, &ExecError{Code: "22008", Message: `date out of range: "` + text + `"`}
}
