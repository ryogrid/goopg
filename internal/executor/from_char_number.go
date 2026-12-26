package executor

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/utils/misc"
)

// numReader is the to_number side of NUMProc.
type numReader struct {
	num      *numDesc
	in       string // what is left
	sign     byte
	digits   []byte
	readPre  int
	readPost int
	readDec  bool
	locale   numLocale
}

func (r *numReader) has(prefix string) bool { return prefix != "" && strings.HasPrefix(r.in, prefix) }

// eatNonData is NUM_eat_non_data_chars.
func (r *numReader) eatNonData(n int) {
	for ; n > 0 && r.in != "" && !strings.ContainsRune("0123456789.,+-", rune(r.in[0])); n-- {
		r.skipChar()
	}
}

func (r *numReader) skipChar() {
	_, n := utf8.DecodeRuneInString(r.in)
	r.in = r.in[n:]
}

// part is NUM_numpart_from_char and the step over the character that follows it.
func (r *numReader) part(id numID) {
	step := func() {
		if r.in != "" {
			r.in = r.in[1:]
		}
	}
	defer step()
	if r.in[0] == ' ' {
		r.in = r.in[1:]
	}
	if r.in == "" {
		return
	}
	if r.sign == ' ' && (id == num0 || id == num9) && r.readPre+r.readPost == 0 {
		if r.num.has(numFLSign) && r.num.lsign == numLSignPre {
			if r.has(r.locale.negative) {
				r.in, r.sign = r.in[len(r.locale.negative):], '-'
			} else if r.has(r.locale.positive) {
				r.in, r.sign = r.in[len(r.locale.positive):], '+'
			}
		} else if r.in[0] == '-' || r.num.has(numFBracket) && r.in[0] == '<' {
			r.in, r.sign = r.in[1:], '-'
		} else if r.in[0] == '+' {
			r.in, r.sign = r.in[1:], '+'
		}
	}
	if r.in == "" {
		return
	}
	read := false
	if dchIsDigit(r.in[0]) {
		if r.readDec && r.readPost == r.num.post {
			return
		}
		r.digits = append(r.digits, r.in[0])
		if r.readDec {
			r.readPost++
		} else {
			r.readPre++
		}
		read = true
	} else if r.num.has(numFDecimal) && !r.readDec && r.has(r.locale.decimal) {
		r.in = r.in[len(r.locale.decimal)-1:]
		r.digits = append(r.digits, '.')
		r.readDec, read = true, true
	}
	// The sign behind the last digit.
	if r.sign != ' ' || r.readPre+r.readPost == 0 {
		return
	}
	if r.num.has(numFLSign) && read && len(r.in) > 1 && !dchIsDigit(r.in[1]) {
		before := r.in
		r.in = r.in[1:]
		if r.has(r.locale.negative) {
			r.in, r.sign = r.in[len(r.locale.negative)-1:], '-'
		} else if r.has(r.locale.positive) {
			r.in, r.sign = r.in[len(r.locale.positive)-1:], '+'
		} else {
			r.in = before
		}
	} else if !read && !r.num.has(numFLSign) && r.num.flag&(numFPlus|numFMinus) != 0 && (r.in[0] == '-' || r.in[0] == '+') {
		r.sign = r.in[0]
	}
}

// signPattern reads MI, PL or SG.
func (r *numReader) signPattern(signs string) {
	if strings.IndexByte(signs, r.in[0]) >= 0 {
		r.sign, r.in = r.in[0], r.in[1:]
	} else {
		r.eatNonData(1)
	}
}

// toNumber is numeric_to_number: NUM_processor for input, and numeric_in.
func toNumber(text, format string, conv misc.LocaleConv) (Datum, error) {
	if format == "" {
		return NullDatum, nil
	}
	nodes, n, err := parseNumFormat(format)
	if err != nil {
		return Datum{}, err
	}
	if n.has(numFEEEE) {
		return Datum{}, &ExecError{Code: "0A000", Message: `"EEEE" not supported for input`}
	}
	r := &numReader{num: n, in: text, sign: ' ', locale: prepareNumLocale(n, conv)}
	for _, node := range nodes {
		if r.in == "" {
			break
		}
		if !node.action {
			if utf8.RuneStart(node.ch) { // one character of the input for one of the format
				r.skipChar()
			}
			continue
		}
		switch node.id {
		case num9, num0, numDec, numD:
			r.part(node.id)
		case numComma:
			if !n.has(numFFillMode) && r.in[0] == ',' {
				r.in = r.in[1:]
			}
		case numG:
			if !n.has(numFFillMode) && r.has(r.locale.thousands) {
				r.in = r.in[len(r.locale.thousands):]
			}
		case numL:
			r.eatNonData(utf8.RuneCountInString(r.locale.currency))
		case numRN, numRNLower:
			value := r.roman()
			if value < 0 {
				return Datum{}, &ExecError{Code: "22P02", Message: "invalid Roman numeral"}
			}
			digits := strconv.Itoa(value)
			r.digits = append(r.digits, digits...)
			n.pre, n.post = len(digits), 0
		case numTH, numTHLower:
			if !n.has(numFRoman) && !n.has(numFDecimal) {
				r.eatNonData(2)
			}
		case numMI:
			r.signPattern("-")
		case numPL:
			r.signPattern("+")
		case numSG:
			r.signPattern("+-")
		}
	}
	number := string(r.sign) + strings.TrimSuffix(string(r.digits), ".")
	mantissa, scale, err := parseNumeric(number)
	if err != nil {
		return Datum{}, &ExecError{Code: "22P02", Message: `invalid input syntax for type numeric: "` + number + `"`}
	}
	d, err := applyNumericTypmod(newNumeric(mantissa, int(scale)), n.pre+n.multi+r.readPost, r.readPost)
	if err != nil || !n.has(numFMulti) {
		return d, err
	}
	factor, err := numericMathResult("power", []Datum{NewIntDatum(10), NewIntDatum(int64(-n.multi))})
	if err != nil {
		return Datum{}, err
	}
	return numericMul(d, factor)
}

const maxRomanLen = 15

var romanValues = map[byte]int{'I': 1, 'V': 5, 'X': 10, 'L': 50, 'C': 100, 'D': 500, 'M': 1000}

// roman is roman_to_int: -1 for invalid input.
func (r *numReader) roman() int {
	r.in = strings.TrimLeft(r.in, " \t\n\v\f\r")
	var values []int
	for len(values) < maxRomanLen && r.in != "" {
		v := romanValues[strings.ToUpper(r.in[:1])[0]]
		if v == 0 {
			break
		}
		values = append(values, v)
		r.in = r.in[1:]
	}
	if len(values) == 0 {
		return -1
	}
	result, repeat, subtracted := 0, 1, 0
	seen := map[int]bool{} // V, L and D
	misplaced := func(v int) bool {
		for _, five := range []int{5, 50, 500} {
			if seen[five] && v >= five {
				return true
			}
		}
		if v == 5 || v == 50 || v == 500 {
			seen[v] = true
		}
		return false
	}
	for i := 0; i < len(values); i++ {
		v := values[i]
		if subtracted > 0 && v >= subtracted || misplaced(v) {
			return -1
		}
		if i+1 == len(values) {
			return result + v
		}
		next := values[i+1]
		switch {
		case v < next:
			valid := (v == 1 || v == 10 || v == 100) && (next == 5*v || next == 10*v)
			if !valid || repeat > 1 || misplaced(next) {
				return -1
			}
			i++
			repeat, subtracted = 1, v
			result += next - v
			continue
		case v == next:
			if repeat++; repeat > 3 {
				return -1
			}
		default:
			repeat = 1
		}
		result += v
	}
	return result
}
