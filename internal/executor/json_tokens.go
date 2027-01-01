package executor

import (
	"encoding/json"
	"errors"
	"io"
)

// jsonTokens reads the tokens of one JSON text as encoding/json's Decoder does
// with UseNumber — Token returns json.Delim, string, json.Number, bool or nil,
// separators are checked and skipped, More reports whether the current array
// or object has another element — but with no nesting limit.
//
// Why: since Go 1.27 the Decoder refuses input nested more than 10000 deep,
// so a 14000-deep jsonb value failed "invalid input syntax for type json".
// PostgreSQL's parser has no such limit; only check_stack_depth stops it,
// which parseJSONBValue emulates (stackAllows). AI-20270101-050132-003,
// M0150-0153.
type jsonTokens struct {
	s     string
	i     int
	state jsonTokState
	stack []jsonTokState // the state to resume after each open container
}

type jsonTokState uint8

const (
	jtTop jsonTokState = iota
	jtArrayStart
	jtArrayValue
	jtArrayComma
	jtObjectStart
	jtObjectKey
	jtObjectColon
	jtObjectValue
	jtObjectComma
)

var errJSONSyntax = errors.New("invalid json")

func newJSONTokens(s string) *jsonTokens { return &jsonTokens{s: s} }

func (t *jsonTokens) skipSpace() {
	for t.i < len(t.s) {
		switch t.s[t.i] {
		case ' ', '\t', '\n', '\r':
			t.i++
		default:
			return
		}
	}
}

func (t *jsonTokens) valueAllowed() bool {
	switch t.state {
	case jtTop, jtArrayStart, jtArrayValue, jtObjectValue:
		return true
	}
	return false
}

func (t *jsonTokens) valueEnd() {
	switch t.state {
	case jtArrayStart, jtArrayValue:
		t.state = jtArrayComma
	case jtObjectValue:
		t.state = jtObjectComma
	}
}

// More is Decoder.More: another element follows in the current array or
// object.
func (t *jsonTokens) More() bool {
	t.skipSpace()
	return t.i < len(t.s) && t.s[t.i] != ']' && t.s[t.i] != '}'
}

// Token is Decoder.Token; io.EOF at the end of a complete text.
func (t *jsonTokens) Token() (json.Token, error) {
	for {
		t.skipSpace()
		if t.i >= len(t.s) {
			if t.state == jtTop && len(t.stack) == 0 {
				return nil, io.EOF
			}
			return nil, io.ErrUnexpectedEOF
		}
		switch c := t.s[t.i]; c {
		case '[', '{':
			if !t.valueAllowed() {
				return nil, errJSONSyntax
			}
			t.i++
			t.stack = append(t.stack, t.state)
			if c == '[' {
				t.state = jtArrayStart
			} else {
				t.state = jtObjectStart
			}
			return json.Delim(c), nil
		case ']', '}':
			if c == ']' && t.state != jtArrayStart && t.state != jtArrayComma ||
				c == '}' && t.state != jtObjectStart && t.state != jtObjectComma {
				return nil, errJSONSyntax
			}
			t.i++
			t.state = t.stack[len(t.stack)-1]
			t.stack = t.stack[:len(t.stack)-1]
			t.valueEnd()
			return json.Delim(c), nil
		case ':':
			if t.state != jtObjectColon {
				return nil, errJSONSyntax
			}
			t.i++
			t.state = jtObjectValue
		case ',':
			switch t.state {
			case jtArrayComma:
				t.state = jtArrayValue
			case jtObjectComma:
				t.state = jtObjectKey
			default:
				return nil, errJSONSyntax
			}
			t.i++
		case '"':
			s, err := t.str()
			if err != nil {
				return nil, err
			}
			switch t.state {
			case jtObjectStart, jtObjectKey:
				t.state = jtObjectColon
				return s, nil
			}
			if !t.valueAllowed() {
				return nil, errJSONSyntax
			}
			t.valueEnd()
			return s, nil
		default:
			if !t.valueAllowed() {
				return nil, errJSONSyntax
			}
			v, err := t.scalar()
			if err != nil {
				return nil, err
			}
			t.valueEnd()
			return v, nil
		}
	}
}

// str reads a string token; encoding/json does the unescaping (a string is
// one level deep), so escapes and surrogates decode as before.
func (t *jsonTokens) str() (string, error) {
	start := t.i
	t.i++
	plain := true
	for t.i < len(t.s) {
		switch c := t.s[t.i]; {
		case c == '"':
			t.i++
			raw := t.s[start:t.i]
			if plain {
				return raw[1 : len(raw)-1], nil
			}
			var out string
			if err := json.Unmarshal([]byte(raw), &out); err != nil {
				return "", errJSONSyntax
			}
			return out, nil
		case c == '\\':
			plain = false
			t.i += 2
		case c < 0x20:
			return "", errJSONSyntax
		default:
			if c >= 0x80 {
				plain = false // invalid UTF-8 becomes U+FFFD, as the Decoder does
			}
			t.i++
		}
	}
	return "", io.ErrUnexpectedEOF
}

// scalar reads a number or true / false / null.
func (t *jsonTokens) scalar() (json.Token, error) {
	rest := t.s[t.i:]
	for _, lit := range []struct {
		text string
		v    json.Token
	}{{"true", true}, {"false", false}, {"null", nil}} {
		if len(rest) >= len(lit.text) && rest[:len(lit.text)] == lit.text {
			t.i += len(lit.text)
			return lit.v, nil
		}
	}
	start := t.i
	digits := func() int {
		n := 0
		for t.i < len(t.s) && t.s[t.i] >= '0' && t.s[t.i] <= '9' {
			t.i++
			n++
		}
		return n
	}
	if t.i < len(t.s) && t.s[t.i] == '-' {
		t.i++
	}
	switch {
	case t.i < len(t.s) && t.s[t.i] == '0':
		t.i++
	case digits() == 0:
		return nil, errJSONSyntax
	}
	if t.i < len(t.s) && t.s[t.i] == '.' {
		t.i++
		if digits() == 0 {
			return nil, errJSONSyntax
		}
	}
	if t.i < len(t.s) && (t.s[t.i] == 'e' || t.s[t.i] == 'E') {
		t.i++
		if t.i < len(t.s) && (t.s[t.i] == '+' || t.s[t.i] == '-') {
			t.i++
		}
		if digits() == 0 {
			return nil, errJSONSyntax
		}
	}
	// What follows (a stray letter, a second number) is the next Token's to
	// refuse, as with the Decoder.
	return json.Number(t.s[start:t.i]), nil
}
