package executor

import (
	"fmt"
	"unicode/utf8"
)

// A port of the non-incremental lexer and recursive-descent parser of
// PostgreSQL's src/common/jsonapi.c (json_lex, json_lex_string,
// json_lex_number, parse_*), used to describe malformed input the way
// PG does: json_errdetail's DETAIL text and jsonfuncs.c
// report_json_context's "JSON data, line N: ..." CONTEXT, and to check json.
// encoding/json reads the values of jsonb.
// M0095-0004i4b.

type jsonTok int

const (
	jtokInvalid jsonTok = iota
	jtokString
	jtokNumber
	jtokObjectStart
	jtokObjectEnd
	jtokArrayStart
	jtokArrayEnd
	jtokComma
	jtokColon
	jtokTrue
	jtokFalse
	jtokNull
	jtokEnd
)

type jsonErr int

const (
	jsonOK jsonErr = iota
	jsonEscapingInvalid
	jsonEscapingRequired
	jsonExpectedEnd
	jsonExpectedColon
	jsonExpectedJSON
	jsonExpectedMore
	jsonExpectedObjectFirst
	jsonExpectedObjectNext
	jsonExpectedArrayNext
	jsonExpectedString
	jsonInvalidToken
	jsonUnicodeCodePointZero
	jsonUnicodeEscapeFormat
	jsonUnicodeHighSurrogate
	jsonUnicodeLowSurrogate
	jsonTooDeep // the ereport of check_stack_depth
)

type jsonParseCtx int

const (
	jctxValue jsonParseCtx = iota
	jctxString
	jctxArrayNext
	jctxObjectStart
	jctxObjectLabel
	jctxObjectNext
	jctxEnd
)

// jsonLexer is JsonLexContext. tokStart is -1 for PG's NULL token_start.
type jsonLexer struct {
	in          string
	tokStart    int
	tokTerm     int
	tokType     jsonTok
	lineNo      int
	lineStart   int
	needEscapes bool
	depth       int
	ctx         *Context // for max_stack_depth; may be nil
}

func jsonAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c >= 0x80
}

// charEnd is FAIL_AT_CHAR_END's terminator: the end of the character at s.
func (l *jsonLexer) charEnd(s int) int {
	_, n := utf8.DecodeRuneInString(l.in[s:])
	if s+n > len(l.in) {
		return len(l.in)
	}
	return s + n
}

func (l *jsonLexer) lex() jsonErr {
	s := l.tokTerm
	end := len(l.in)
	for s < end && (l.in[s] == ' ' || l.in[s] == '\t' || l.in[s] == '\n' || l.in[s] == '\r') {
		if l.in[s] == '\n' {
			l.lineNo++
			l.lineStart = s + 1
		}
		s++
	}
	l.tokStart = s
	if s >= end {
		l.tokStart = -1
		l.tokTerm = s
		l.tokType = jtokEnd
		return jsonOK
	}
	c := l.in[s]
	single := jtokInvalid
	switch c {
	case '{':
		single = jtokObjectStart
	case '}':
		single = jtokObjectEnd
	case '[':
		single = jtokArrayStart
	case ']':
		single = jtokArrayEnd
	case ',':
		single = jtokComma
	case ':':
		single = jtokColon
	}
	if single != jtokInvalid {
		l.tokTerm = s + 1
		l.tokType = single
		return jsonOK
	}
	switch {
	case c == '"':
		if e := l.lexString(); e != jsonOK {
			return e
		}
		l.tokType = jtokString
		return jsonOK
	case c == '-':
		if e := l.lexNumber(s + 1); e != jsonOK {
			return e
		}
		l.tokType = jtokNumber
		return jsonOK
	case c >= '0' && c <= '9':
		if e := l.lexNumber(s); e != jsonOK {
			return e
		}
		l.tokType = jtokNumber
		return jsonOK
	}
	p := s
	for p < end && jsonAlnum(l.in[p]) {
		p++
	}
	if p == s {
		l.tokTerm = s + 1
		return jsonInvalidToken
	}
	l.tokTerm = p
	switch l.in[s:p] {
	case "true":
		l.tokType = jtokTrue
	case "false":
		l.tokType = jtokFalse
	case "null":
		l.tokType = jtokNull
	default:
		return jsonInvalidToken
	}
	return jsonOK
}

func isHex(c byte) (int, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0'), true
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10, true
	}
	return 0, false
}

func (l *jsonLexer) lexString() jsonErr {
	end := len(l.in)
	hi := -1
	s := l.tokStart
	for {
		s++
		if s >= end {
			l.tokTerm = s
			return jsonInvalidToken
		}
		c := l.in[s]
		switch {
		case c == '"':
			if hi != -1 {
				l.tokTerm = s + 1
				return jsonUnicodeLowSurrogate
			}
			l.tokTerm = s + 1
			return jsonOK
		case c == '\\':
			s++
			if s >= end {
				l.tokTerm = s
				return jsonInvalidToken
			}
			if l.in[s] == 'u' {
				ch := 0
				for i := 1; i <= 4; i++ {
					s++
					if s >= end {
						l.tokTerm = s
						return jsonInvalidToken
					}
					v, ok := isHex(l.in[s])
					if !ok {
						l.tokTerm = l.charEnd(s)
						return jsonUnicodeEscapeFormat
					}
					ch = ch*16 + v
				}
				if l.needEscapes {
					switch {
					case ch >= 0xD800 && ch <= 0xDBFF:
						if hi != -1 {
							l.tokTerm = l.charEnd(s)
							return jsonUnicodeHighSurrogate
						}
						hi = ch
						continue
					case ch >= 0xDC00 && ch <= 0xDFFF:
						if hi == -1 {
							l.tokTerm = l.charEnd(s)
							return jsonUnicodeLowSurrogate
						}
						hi = -1
						continue
					}
					if hi != -1 {
						l.tokTerm = l.charEnd(s)
						return jsonUnicodeLowSurrogate
					}
					if ch == 0 {
						l.tokTerm = l.charEnd(s)
						return jsonUnicodeCodePointZero
					}
				}
			} else {
				if l.needEscapes && hi != -1 {
					l.tokTerm = l.charEnd(s)
					return jsonUnicodeLowSurrogate
				}
				switch l.in[s] {
				case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				default:
					l.tokStart = s
					l.tokTerm = l.charEnd(s)
					return jsonEscapingInvalid
				}
			}
		default:
			if l.needEscapes && hi != -1 {
				l.tokTerm = l.charEnd(s)
				return jsonUnicodeLowSurrogate
			}
			if c <= 31 {
				l.tokTerm = s
				return jsonEscapingRequired
			}
		}
	}
}

func (l *jsonLexer) lexNumber(s int) jsonErr {
	end := len(l.in)
	bad := false
	digits := func() {
		for s < end && l.in[s] >= '0' && l.in[s] <= '9' {
			s++
		}
	}
	switch {
	case s < end && l.in[s] == '0':
		s++
	case s < end && l.in[s] >= '1' && l.in[s] <= '9':
		digits()
	default:
		bad = true
	}
	if s < end && l.in[s] == '.' {
		s++
		if s == end || l.in[s] < '0' || l.in[s] > '9' {
			bad = true
		} else {
			digits()
		}
	}
	if s < end && (l.in[s] == 'e' || l.in[s] == 'E') {
		s++
		if s < end && (l.in[s] == '+' || l.in[s] == '-') {
			s++
		}
		if s == end || l.in[s] < '0' || l.in[s] > '9' {
			bad = true
		} else {
			digits()
		}
	}
	for s < end && jsonAlnum(l.in[s]) {
		s++
		bad = true
	}
	l.tokTerm = s
	if bad {
		return jsonInvalidToken
	}
	return jsonOK
}

func (l *jsonLexer) reportParseError(ctx jsonParseCtx) jsonErr {
	if l.tokStart < 0 || l.tokType == jtokEnd {
		return jsonExpectedMore
	}
	switch ctx {
	case jctxEnd:
		return jsonExpectedEnd
	case jctxValue:
		return jsonExpectedJSON
	case jctxString:
		return jsonExpectedString
	case jctxArrayNext:
		return jsonExpectedArrayNext
	case jctxObjectStart:
		return jsonExpectedObjectFirst
	case jctxObjectLabel:
		return jsonExpectedColon
	}
	return jsonExpectedObjectNext
}

func (l *jsonLexer) expect(ctx jsonParseCtx, t jsonTok) jsonErr {
	if l.tokType == t {
		return l.lex()
	}
	return l.reportParseError(ctx)
}

func (l *jsonLexer) parseValue() jsonErr {
	switch l.tokType {
	case jtokObjectStart:
		return l.parseObject()
	case jtokArrayStart:
		return l.parseArray()
	case jtokString, jtokNumber, jtokTrue, jtokFalse, jtokNull:
		return l.lex()
	}
	return l.reportParseError(jctxValue)
}

func (l *jsonLexer) parseObjectField() jsonErr {
	if l.tokType != jtokString {
		return l.reportParseError(jctxString)
	}
	if e := l.lex(); e != jsonOK {
		return e
	}
	if e := l.expect(jctxObjectLabel, jtokColon); e != jsonOK {
		return e
	}
	return l.parseValue()
}

func (l *jsonLexer) parseObject() jsonErr {
	if l.depth++; !stackAllows(l.ctx, l.depth, jsonLevelBytes) {
		return jsonTooDeep
	}
	defer func() { l.depth-- }()
	if e := l.lex(); e != jsonOK {
		return e
	}
	switch l.tokType {
	case jtokString:
		e := l.parseObjectField()
		for e == jsonOK && l.tokType == jtokComma {
			if e = l.lex(); e != jsonOK {
				break
			}
			e = l.parseObjectField()
		}
		if e != jsonOK {
			return e
		}
	case jtokObjectEnd:
	default:
		return l.reportParseError(jctxObjectStart)
	}
	return l.expect(jctxObjectNext, jtokObjectEnd)
}

func (l *jsonLexer) parseArray() jsonErr {
	if l.depth++; !stackAllows(l.ctx, l.depth, jsonLevelBytes) {
		return jsonTooDeep
	}
	defer func() { l.depth-- }()
	if e := l.lex(); e != jsonOK {
		return e
	}
	if l.tokType != jtokArrayEnd {
		e := l.parseValue()
		for e == jsonOK && l.tokType == jtokComma {
			if e = l.lex(); e != jsonOK {
				break
			}
			e = l.parseValue()
		}
		if e != jsonOK {
			return e
		}
	}
	return l.expect(jctxArrayNext, jtokArrayEnd)
}

// parse is pg_parse_json without semantic actions.
func (l *jsonLexer) parse() jsonErr {
	if e := l.lex(); e != jsonOK {
		return e
	}
	if e := l.parseValue(); e != jsonOK {
		return e
	}
	return l.expect(jctxEnd, jtokEnd)
}

func (l *jsonLexer) tokenText() string {
	if l.tokStart < 0 || l.tokTerm < l.tokStart {
		return ""
	}
	return l.in[l.tokStart:l.tokTerm]
}

// detail is json_errdetail.
func (l *jsonLexer) detail(e jsonErr) string {
	tok := l.tokenText()
	switch e {
	case jsonEscapingInvalid:
		return fmt.Sprintf("Escape sequence \"\\%s\" is invalid.", tok)
	case jsonEscapingRequired:
		return fmt.Sprintf("Character with value 0x%02x must be escaped.", l.in[l.tokTerm])
	case jsonExpectedEnd:
		return fmt.Sprintf("Expected end of input, but found \"%s\".", tok)
	case jsonExpectedArrayNext:
		return fmt.Sprintf("Expected \",\" or \"]\", but found \"%s\".", tok)
	case jsonExpectedColon:
		return fmt.Sprintf("Expected \":\", but found \"%s\".", tok)
	case jsonExpectedJSON:
		return fmt.Sprintf("Expected JSON value, but found \"%s\".", tok)
	case jsonExpectedMore:
		return "The input string ended unexpectedly."
	case jsonExpectedObjectFirst:
		return fmt.Sprintf("Expected string or \"}\", but found \"%s\".", tok)
	case jsonExpectedObjectNext:
		return fmt.Sprintf("Expected \",\" or \"}\", but found \"%s\".", tok)
	case jsonExpectedString:
		return fmt.Sprintf("Expected string, but found \"%s\".", tok)
	case jsonInvalidToken:
		return fmt.Sprintf("Token \"%s\" is invalid.", tok)
	case jsonUnicodeCodePointZero:
		return "\\u0000 cannot be converted to text."
	case jsonUnicodeEscapeFormat:
		return "\"\\u\" must be followed by four hexadecimal digits."
	case jsonUnicodeHighSurrogate:
		return "Unicode high surrogate must not follow a high surrogate."
	case jsonUnicodeLowSurrogate:
		return "Unicode low surrogate must follow a high surrogate."
	}
	return ""
}

// context is jsonfuncs.c report_json_context: the current line up to the
// end of the offending token, keeping at most the last 50 bytes (whole
// characters), with "..." where text was cut on either side.
func (l *jsonLexer) context() string {
	lineStart := l.lineStart
	cs, ce := lineStart, l.tokTerm
	for ce-cs >= 50 {
		_, n := utf8.DecodeRuneInString(l.in[cs:ce])
		if n < 1 {
			n = 1
		}
		cs += n
	}
	if cs-lineStart <= 3 {
		cs = lineStart
	}
	prefix, suffix := "", ""
	if cs > lineStart {
		prefix = "..."
	}
	if l.tokType != jtokEnd && ce < len(l.in) && l.in[ce] != '\n' && l.in[ce] != '\r' {
		suffix = "..."
	}
	return fmt.Sprintf("JSON data, line %d: %s%s%s", l.lineNo, prefix, l.in[cs:ce], suffix)
}

// jsonInputError is json_errsave_error for malformed json/jsonb input: the
// 22P02 "invalid input syntax for type json" error (22P05 for \u0000)
// with PG's DETAIL and CONTEXT. needEscapes is true for jsonb, which
// de-escapes strings and so rejects \u0000 and lone surrogates. When the
// port finds no error (input encoding/json rejected for another reason),
// it returns the bare message.
func jsonInputError(ctx *Context, s string, needEscapes bool) *ExecError {
	l := &jsonLexer{in: s, lineNo: 1, needEscapes: needEscapes, ctx: ctx}
	return l.inputError(l.parse())
}

func (l *jsonLexer) inputError(e jsonErr) *ExecError {
	if e == jsonTooDeep {
		return stackDepthError(l.ctx)
	}
	if e == jsonOK {
		return &ExecError{Code: "22P02", Message: "invalid input syntax for type json"}
	}
	if e == jsonUnicodeCodePointZero {
		return &ExecError{Code: "22P05", Message: "unsupported Unicode escape sequence",
			Detail: l.detail(e), Context: l.context()}
	}
	return &ExecError{Code: "22P02", Message: "invalid input syntax for type json",
		Detail: l.detail(e), Context: l.context()}
}
