package rexpr

// Constants. A Const holds the text its type's output function prints, so
// reading a literal means input followed by output. The text goes to another
// server: a type is accepted only when that canonical form is certain, either
// because it is computed here or because goopg's result is checked against the
// form the output function can produce.

import (
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
)

var (
	intText      = regexp.MustCompile(`^[+-]?[0-9]+$`)
	floatText    = regexp.MustCompile(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?$`)
	decimalText  = regexp.MustCompile(`^([+-]?)([0-9]*)(\.[0-9]*)?$`)
	numericOut   = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
	dateOut      = regexp.MustCompile(`^([0-9]{4,}-[0-9]{2}-[0-9]{2}( BC)?|-?infinity)$`)
	timeOut      = regexp.MustCompile(`^[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?$`)
	timetzOut    = regexp.MustCompile(`^[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?[+-][0-9]{2}(:[0-9]{2}){0,2}$`)
	timestampOut = regexp.MustCompile(`^([0-9]{4,}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?( BC)?|-?infinity)$`)
	tstzOut      = regexp.MustCompile(`^([0-9]{4,}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?[+-][0-9]{2}(:[0-9]{2}){0,2}( BC)?|-?infinity)$`)
	intervalOut  = regexp.MustCompile(`^([+-]?[0-9]+ years?)?( ?[+-]?[0-9]+ mons?)?( ?[+-]?[0-9]+ days?)?( ?[+-]?[0-9]{2,}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?)?$`)
	uuidOut      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	macaddrOut   = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
	bitText      = regexp.MustCompile(`^[01]*$`)
	hexBytes     = regexp.MustCompile(`^\\x([0-9a-fA-F]{2})*$`)
	// The special date and time inputs mean "now" or a fixed instant that
	// goopg does not always print as one.
	dateWords = regexp.MustCompile(`(?i)now|today|tomorrow|yesterday|epoch|allballs`)
)

// input reads a literal of a built-in base type, enum or array and returns its
// canonical text. typmod is only given for interval.
func (r *resolver) input(typ uint32, typmod int32, s string) string {
	t := r.c.Type(typ)
	if t == nil {
		fail("unknown type")
	}
	if typmod != -1 {
		fail("interval literal with a type modifier")
	}
	if t.TypType == 'e' {
		if e, ok := r.c.mem.LookupEnumByOID(typ); ok {
			for _, v := range e.Values {
				if v.Label == s {
					return s
				}
			}
		}
		fail("no such enum label")
	}
	if t.Subscript == 'a' {
		return r.arrayInput(t.Elem, s)
	}
	trimmed := strings.Trim(s, " \t\n\r\v\f")
	switch typ {
	case textOID, varcharOID, bpcharOID:
		return s
	case nameOID:
		if len(s) < 64 {
			return s
		}
	case charOID:
		if len(s) == 1 && s[0] < utf8.RuneSelf && s[0] != '\\' {
			return s
		}
	case boolOID:
		if v, ok := parseBool(trimmed); ok {
			return v
		}
	case int2OID, int4OID, int8OID:
		bits := map[uint32]int{int2OID: 16, int4OID: 32, int8OID: 64}[typ]
		if intText.MatchString(trimmed) {
			if n, err := strconv.ParseInt(trimmed, 10, bits); err == nil {
				return strconv.FormatInt(n, 10)
			}
		}
	case oidOID:
		if n, err := strconv.ParseUint(trimmed, 10, 32); err == nil && intText.MatchString(trimmed) {
			return strconv.FormatUint(n, 10)
		}
	case tidOID:
		if tid, err := executor.ParseTID(s); err == nil {
			return fmt.Sprintf("(%d,%d)", tid.Block, tid.Offset)
		}
	case float4OID, float8OID:
		return floatInput(trimmed, typ == float4OID)
	case numericOID:
		return r.numericInput(trimmed)
	case byteaOID:
		if hexBytes.MatchString(s) {
			return strings.ToLower(s)
		}
		if !strings.Contains(s, `\`) {
			const digits = "0123456789abcdef"
			b := []byte(`\x`)
			for i := 0; i < len(s); i++ {
				b = append(b, digits[s[i]>>4], digits[s[i]&15])
			}
			return string(b)
		}
	case bitOID, varbitOID:
		if len(s) > 0 && (s[0] == 'b' || s[0] == 'B') {
			s = s[1:]
		}
		if bitText.MatchString(s) {
			return s
		}
	case jsonOID:
		r.eval(literalSQL(s)+"::json", typ)
		return s
	case dateOID, timeOID, timestampOID, timestamptzOID, timetzOID:
		if !dateWords.MatchString(s) {
			return r.checked(typ, r.eval(literalSQL(s)+"::"+t.Name, typ))
		}
	case 869: // inet
		if p, err := netip.ParsePrefix(s); err == nil && p.Addr().Is4() {
			return strings.TrimSuffix(p.String(), "/32")
		}
		if a, err := netip.ParseAddr(s); err == nil && a.Is4() {
			return a.String()
		}
	case jsonbOID:
		if !strings.Contains(s, `\u0000`) { // an error goopg does not raise
			return r.eval(literalSQL(s)+"::jsonb", typ)
		}
	case intervalOID, 2950 /* uuid */, 829, /* macaddr */
		3904, 3906, 3912, 3926 /* int4, num, date and int8 ranges */ :
		return r.checked(typ, r.eval(literalSQL(s)+"::"+t.Name, typ))
	}
	fail("literal of type " + t.Name)
	return ""
}

// checked accepts text only if it is of the form typ's output function prints.
func (r *resolver) checked(typ uint32, text string) string {
	form := map[uint32]*regexp.Regexp{
		dateOID: dateOut, timeOID: timeOut, timetzOID: timetzOut, timestampOID: timestampOut, timestamptzOID: tstzOut,
		intervalOID: intervalOut, 2950: uuidOut, 829: macaddrOut, numericOID: numericOut,
	}[typ]
	if form != nil && (text == "" || !form.MatchString(text)) {
		fail("no canonical text")
	}
	return text
}

func parseBool(s string) (string, bool) {
	s = strings.ToLower(s)
	if s == "" {
		return "", false
	}
	for _, w := range []string{"true", "yes"} {
		if strings.HasPrefix(w, s) {
			return "t", true
		}
	}
	for _, w := range []string{"false", "no"} {
		if strings.HasPrefix(w, s) {
			return "f", true
		}
	}
	switch s {
	case "on", "1":
		return "t", true
	case "of", "off", "0":
		return "f", true
	}
	return "", false
}

func floatInput(s string, single bool) string {
	switch strings.ToLower(strings.TrimPrefix(s, "+")) {
	case "nan":
		return "NaN"
	case "inf", "infinity":
		return "Infinity"
	case "-inf", "-infinity":
		return "-Infinity"
	}
	bits := 64
	if single {
		bits = 32
	}
	f, err := strconv.ParseFloat(s, bits)
	if err != nil || !floatText.MatchString(s) {
		fail("float literal")
	}
	if f == 0 && strings.ContainsAny(strings.ToLower(s)[:strings.IndexAny(strings.ToLower(s)+"e", "e")], "123456789") {
		fail("float literal out of range")
	}
	if f == 0 && math.Signbit(f) {
		return "-0"
	}
	return catalog.PGFloatOut(f, bits)
}

func (r *resolver) numericInput(s string) string {
	switch strings.ToLower(s) {
	case "nan":
		return "NaN"
	}
	if m := decimalText.FindStringSubmatch(s); m != nil && (m[2] != "" || len(m[3]) > 1) {
		whole := strings.TrimLeft(m[2], "0")
		if whole == "" {
			whole = "0"
		}
		out := whole
		if len(m[3]) > 1 {
			out += m[3]
		}
		if m[1] == "-" && strings.Trim(out, "0.") != "" {
			out = "-" + out
		}
		return out
	}
	if !floatText.MatchString(s) {
		fail("numeric literal")
	}
	return r.checked(numericOID, r.eval(literalSQL(s)+"::numeric", numericOID))
}

func (r *resolver) arrayInput(elem uint32, s string) string {
	items := parseArray(elem, s)
	for _, n := range items {
		if c := n.(*Const); !c.IsNull {
			c.Value = r.input(elem, -1, c.Value)
		}
	}
	return arrayOut(items)
}

// parseArray splits a one-dimensional array literal with default bounds; the
// constants hold the elements' text as written.
func parseArray(elem uint32, s string) []Node {
	s = strings.Trim(s, " \t\n\r\v\f")
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		fail("array literal")
	}
	body := s[1 : len(s)-1]
	if strings.Trim(body, " \t\n\r\v\f") == "" {
		return nil
	}
	var items []Node
	for i := 0; ; {
		for i < len(body) && isSpace(body[i]) {
			i++
		}
		var b strings.Builder
		quoted := false
		end := 0 // length of b up to the last non-space character
		for i < len(body) && body[i] != ',' {
			switch ch := body[i]; {
			case ch == '"':
				if quoted || b.Len() > 0 {
					fail("array literal")
				}
				quoted = true
				for i++; i < len(body) && body[i] != '"'; i++ {
					if body[i] == '\\' {
						i++
					}
					if i < len(body) {
						b.WriteByte(body[i])
					}
				}
				if i >= len(body) {
					fail("array literal")
				}
				end = b.Len()
			case ch == '{' || ch == '}':
				fail("multidimensional array literal")
			case ch == '\\':
				fail("array literal")
			case quoted:
				if !isSpace(ch) {
					fail("array literal")
				}
			default:
				b.WriteByte(ch)
				if !isSpace(ch) {
					end = b.Len()
				}
			}
			i++
		}
		text := b.String()[:end]
		item := &Const{Base: Base{TypeOID: elem, TypeMod: -1}}
		switch {
		case !quoted && text == "":
			fail("array literal")
		case !quoted && strings.EqualFold(text, "null"):
			item.IsNull = true
		default:
			item.Value = text
		}
		items = append(items, item)
		if i >= len(body) {
			break
		}
		i++ // the comma
	}
	return items
}

func isSpace(b byte) bool { return b == ' ' || b >= '\t' && b <= '\r' }

// arrayOut is array_out for a one-dimensional array of constants.
func arrayOut(items []Node) string {
	if len(items) == 0 {
		return "{}"
	}
	var b strings.Builder
	for i, n := range items {
		if i == 0 {
			b.WriteByte('{')
		} else {
			b.WriteByte(',')
		}
		c := n.(*Const)
		if c.IsNull {
			b.WriteString("NULL")
			continue
		}
		if c.Value != "" && !strings.EqualFold(c.Value, "null") && !strings.ContainsAny(c.Value, "\"\\{}, \t\n\r\v\f") {
			b.WriteString(c.Value)
			continue
		}
		b.WriteByte('"')
		for j := 0; j < len(c.Value); j++ {
			if c.Value[j] == '"' || c.Value[j] == '\\' {
				b.WriteByte('\\')
			}
			b.WriteByte(c.Value[j])
		}
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func literalSQL(s string) string {
	out := "'" + strings.ReplaceAll(s, "'", "''") + "'"
	if strings.Contains(s, `\`) {
		out = " E" + strings.ReplaceAll(out, `\`, `\\`)
	}
	return out
}

// evalCatalog is a catalog without user objects, so that none can stand in for a
// built-in one that eval means.
var evalCatalog = sync.OnceValue(func() catalog.Catalog { return catalog.NewInMemory() })

// eval runs a constant expression in goopg and returns the text of its result,
// which has type typ.
func (r *resolver) eval(sql string, typ uint32) string {
	if (typ == timestamptzOID || typ == timetzOID) && r.s.Settings == nil {
		fail("the session's time zone is not known")
	}
	if typ == intervalOID && r.s.Settings != nil {
		if v, _ := r.s.Settings("intervalstyle"); strings.EqualFold(v, "sql_standard") {
			fail("interval under IntervalStyle sql_standard") // it changes how signs are read, which goopg ignores
		}
	}
	in := executor.ConstContext(evalCatalog(), r.s.Settings)
	in.Now = r.s.Now
	out := executor.ConstContext(evalCatalog(), func(name string) (string, bool) {
		switch strings.ToLower(name) { // set_transmission_modes
		case "datestyle":
			return "ISO, MDY", true
		case "intervalstyle":
			return "postgres", true
		case "extra_float_digits":
			return "3", true
		}
		if r.s.Settings == nil {
			return "", false
		}
		return r.s.Settings(name)
	})
	out.Now = r.s.Now
	t := r.c.Type(typ)
	ct := catalog.Type{Name: t.Name}
	if t.Subscript == 'a' {
		ct = catalog.Type{Name: r.c.Type(t.Elem).Name, IsArray: true}
	}
	text, isNull, err := executor.EvalConstSQL(sql, ct, in, out)
	if err != nil {
		fail(err.Error())
	}
	if isNull {
		fail("unexpected NULL")
	}
	return text
}

// constSQL spells a constant for eval.
func (r *resolver) constSQL(c *Const) string {
	t := r.c.Type(c.TypeOID)
	if t == nil || t.Schema != "" {
		fail("constant of a user type")
	}
	name := t.Name
	if t.Subscript == 'a' {
		name = r.c.Type(t.Elem).Name + "[]"
	}
	if name == "char" || name == "char[]" {
		name = strings.Replace(name, "char", `"char"`, 1)
	}
	if c.IsNull {
		return "(NULL::" + name + ")"
	}
	if c.TypeOID == bitOID && len(c.Value) != 1 {
		name = "bit(" + strconv.Itoa(max(len(c.Value), 1)) + ")"
	}
	return "(" + literalSQL(c.Value) + "::" + name + ")"
}

// output turns goopg's text of a computed value into the canonical one.
func (r *resolver) output(typ uint32, text string) string {
	switch typ {
	case textOID, varcharOID:
		return text
	case boolOID, int2OID, int4OID, int8OID, oidOID, float4OID, float8OID, numericOID, bitOID, varbitOID, byteaOID:
		return r.input(typ, -1, text)
	case dateOID, timeOID, timestampOID, timestamptzOID, timetzOID, intervalOID:
		return r.checked(typ, text)
	}
	if e := r.c.getElementType(typ); e != 0 {
		switch e {
		case textOID, varcharOID, int2OID, int4OID, int8OID, numericOID, boolOID:
			return r.arrayInput(e, text)
		}
	}
	fail("result type of a constant expression")
	return ""
}
