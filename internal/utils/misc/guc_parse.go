package misc

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// unitConversion is a row of guc.c's memory_unit_conversion_table or
// time_unit_conversion_table: how many base units the unit has.
type unitConversion struct {
	unit       string
	multiplier float64
}

const (
	memoryUnitsHint = `Valid units for this parameter are "B", "kB", "MB", "GB", and "TB".`
	timeUnitsHint   = `Valid units for this parameter are "us", "ms", "s", "min", "h", and "d".`
	intRangeHint    = "Value exceeds integer range."
)

// unitConversions are the rows of each base unit, from the greatest unit to the
// smallest.
var unitConversions = map[Unit][]unitConversion{}

func init() {
	memory := []unitConversion{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"kB", 1 << 10}, {"B", 1}}
	time := []unitConversion{{"d", 86400000}, {"h", 3600000}, {"min", 60000}, {"s", 1000}, {"ms", 1}, {"us", 1.0 / 1000}}
	for _, u := range []Unit{UnitBytes, UnitKB, UnitMB, UnitGB, UnitTB, UnitBlocks, UnitMs, UnitS, UnitMin, UnitH, UnitD} {
		base, isTime, _ := unitBase(u)
		table := memory
		if isTime {
			table = time
		}
		for _, row := range table {
			unitConversions[u] = append(unitConversions[u], unitConversion{row.unit, row.multiplier / base})
		}
	}
}

func unitsHint(u Unit) string {
	if _, isTime, _ := unitBase(u); isTime {
		return timeUnitsHint
	}
	return memoryUnitsHint
}

// unitName is get_config_unit_name with a space in front, or "".
func unitName(u Unit) string {
	switch u {
	case UnitNone:
		return ""
	case UnitBlocks:
		return " " + strconv.Itoa(blockSize/1024) + "kB"
	}
	base, _, _ := unitBase(u)
	for _, row := range unitConversions[u] {
		if row.multiplier == 1 && base > 0 {
			return " " + row.unit
		}
	}
	return ""
}

func isCSpace(c byte) bool { return c == ' ' || c >= '\t' && c <= '\r' }

// convertToBaseUnit is convert_to_base_unit.
func convertToBaseUnit(value float64, unit string, base Unit) (float64, bool) {
	unit = strings.TrimRight(unit, " \t\n\v\f\r")
	rows := unitConversions[base]
	for i, row := range rows {
		if row.unit != unit {
			continue
		}
		value *= row.multiplier
		// A fraction like 30.1GB is rounded to the next smaller unit.
		if i+1 < len(rows) {
			next := rows[i+1].multiplier
			value = math.RoundToEven(value/next) * next
		}
		return value, true
	}
	return 0, false
}

// strtol is strtol(s, &end, 0). end is 0 if there is no number.
func strtol(s string) (n int64, end int, overflow bool) {
	i := 0
	for i < len(s) && isCSpace(s[i]) {
		i++
	}
	start := i
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	sign, base := s[start:i], 10
	if i < len(s) && s[i] == '0' {
		base = 8
		if i+2 < len(s) && s[i+1]|0x20 == 'x' && digitValue(s[i+2]) < 16 {
			i, base = i+2, 16
		}
	}
	digits := i
	for i < len(s) && digitValue(s[i]) < base {
		i++
	}
	if i == digits {
		return 0, 0, false
	}
	n, err := strconv.ParseInt(sign+s[digits:i], base, 64)
	return n, i, err != nil
}

func digitValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c|0x20 >= 'a' && c|0x20 <= 'f':
		return int(c|0x20-'a') + 10
	}
	return 99
}

// strtod is strtod(s, &end). end is 0 if there is no number.
func strtod(s string) (f float64, end int, outOfRange bool) {
	start := 0
	for start < len(s) && isCSpace(s[start]) {
		start++
	}
	for end = len(s); end > start; end-- {
		num := s[start:end]
		if strings.IndexByte(num, '_') >= 0 {
			continue
		}
		digits := strings.TrimLeft(num, "+-")
		hex := len(digits) > 2 && digits[0] == '0' && digits[1]|0x20 == 'x'
		if hex && !strings.ContainsAny(digits, "pP") {
			num += "p0" // C does not need the exponent
		}
		f, err := strconv.ParseFloat(num, 64)
		if err == nil {
			mantissa, _, _ := strings.Cut(strings.ToLower(digits), "e")
			return f, end, !hex && f == 0 && strings.ContainsAny(mantissa, "123456789")
		}
		if errors.Is(err, strconv.ErrRange) {
			return f, end, true
		}
	}
	return 0, 0, false
}

// parseReal is parse_real.
func parseReal(value string, unit Unit) (f float64, hint string, ok bool) {
	f, end, outOfRange := strtod(value)
	if end == 0 || outOfRange {
		return 0, "", false
	}
	return applyUnit(f, value[end:], unit)
}

// parseInt is parse_int.
func parseInt(value string, unit Unit) (n int64, hint string, ok bool) {
	i, end, overflow := strtol(value)
	f := float64(i)
	if overflow || end < len(value) && strings.IndexByte(".eE", value[end]) >= 0 {
		if f, end, overflow = strtod(value); overflow {
			return 0, "", false
		}
	}
	if end == 0 {
		return 0, "", false
	}
	if f, hint, ok = applyUnit(f, value[end:], unit); !ok {
		return 0, hint, false
	}
	f = math.RoundToEven(f)
	if f > math.MaxInt32 || f < math.MinInt32 {
		return 0, intRangeHint, false
	}
	return int64(f), "", true
}

func applyUnit(f float64, rest string, unit Unit) (float64, string, bool) {
	if math.IsNaN(f) {
		return 0, "", false
	}
	rest = strings.TrimLeft(rest, " \t\n\v\f\r")
	if rest == "" {
		return f, "", true
	}
	if unit == UnitNone {
		return 0, "", false
	}
	f, ok := convertToBaseUnit(f, rest, unit)
	if !ok {
		return 0, unitsHint(unit), false
	}
	return f, "", true
}

// parseBool is parse_bool: any beginning of a word that is not ambiguous.
func parseBool(s string) (val, ok bool) {
	if s == "" {
		return false, false
	}
	low := strings.ToLower(s)
	switch low[0] {
	case 't':
		return true, strings.HasPrefix("true", low)
	case 'f':
		return false, strings.HasPrefix("false", low)
	case 'y':
		return true, strings.HasPrefix("yes", low)
	case 'n':
		return false, strings.HasPrefix("no", low)
	case 'o':
		return low == "on", low == "on" || low == "of" || low == "off"
	}
	return low == "1", low == "1" || low == "0"
}

func (v *Variable) invalidValue(value, hint string) error {
	return &ValidationError{Msg: fmt.Sprintf("invalid value for parameter \"%s\": \"%s\"", v.Name, value), Hint: hint}
}

func (v *Variable) canonicalizeInt(value string) (string, error) {
	n, hint, ok := parseInt(value, v.Unit)
	if !ok {
		return "", v.invalidValue(value, hint)
	}
	if (v.MinVal != 0 || v.MaxVal != 0) && (float64(n) < v.MinVal || float64(n) > v.MaxVal) {
		u := unitName(v.Unit)
		return "", &ValidationError{Msg: fmt.Sprintf("%d%s is outside the valid range for parameter \"%s\" (%d%s .. %d%s)",
			n, u, v.Name, int64(v.MinVal), u, int64(v.MaxVal), u)}
	}
	return strconv.FormatInt(n, 10), nil
}

func (v *Variable) canonicalizeReal(value string) (string, error) {
	f, hint, ok := parseReal(value, v.Unit)
	if !ok {
		return "", v.invalidValue(value, hint)
	}
	if (v.MinVal != 0 || v.MaxVal != 0) && (f < v.MinVal || f > v.MaxVal) {
		u := unitName(v.Unit)
		return "", &ValidationError{Msg: fmt.Sprintf("%s%s is outside the valid range for parameter \"%s\" (%s%s .. %s%s)",
			formatPGReal(f), u, v.Name, formatPGReal(v.MinVal), u, formatPGReal(v.MaxVal), u)}
	}
	return strconv.FormatFloat(f, 'g', -1, 64), nil
}

// FormatDisplayValue renders raw, a value as it is stored, as ShowGUCOption does
// with use_units: for SHOW, current_setting() and SET ... FROM CURRENT.
func (v *Variable) FormatDisplayValue(raw string) string {
	switch v.Type {
	case TypeInt:
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || n <= 0 {
			return raw
		}
		for _, row := range unitConversions[v.Unit] {
			if row.multiplier <= 1 || n%int64(row.multiplier) == 0 {
				return strconv.FormatInt(int64(math.RoundToEven(float64(n)/row.multiplier)), 10) + row.unit
			}
		}
	case TypeReal:
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return raw
		}
		rows := unitConversions[v.Unit]
		if f <= 0 || rows == nil {
			return formatPGReal(f)
		}
		var val float64
		var unit string
		for _, row := range rows {
			val, unit = f/row.multiplier, row.unit
			if val > 0 && math.Abs(math.RoundToEven(val)/val-1) <= 1e-8 {
				break
			}
		}
		return formatPGReal(val) + unit
	}
	return raw
}
