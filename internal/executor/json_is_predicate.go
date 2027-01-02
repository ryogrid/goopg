package executor

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/utils/mb"
	"github.com/goopg/goopg/internal/optimizer"
)

// evalJSONIsPredicate is ExecEvalJsonIsPredicate (execExprInterp.c) for the
// keyword-syntax call "is json"(x, suffix) (parser.JSONIsPredicateFunc): suffix is the
// text after IS JSON (" OBJECT", " WITH UNIQUE KEYS"). NULL in, NULL out.
//
//   - text (and the string types coerced to it, and bytea converted from
//     UTF8): the item type comes from the first token, then the whole text
//     must parse as JSON (json_validate), with no duplicate key in any
//     object when WITH UNIQUE KEYS is given;
//   - json: valid by construction, so only the item type and, with WITH
//     UNIQUE KEYS, the duplicate-key pass;
//   - jsonb: the root kind; its keys are unique already.
func evalJSONIsPredicate(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 2 {
		return NullDatum, nil
	}
	v, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil || v.IsNull() {
		return NullDatum, err
	}
	suffix := ""
	if s, err := evalExprSlot(x.Args[1], slot, ctx); err != nil {
		return NullDatum, err
	} else if !s.IsNull() {
		suffix = s.StringValue()
	}
	itemType := strings.TrimSpace(strings.SplitN(strings.TrimSpace(suffix)+" ", " ", 2)[0])
	if itemType == "WITH" {
		itemType = ""
	}
	unique := strings.Contains(suffix, "WITH UNIQUE")

	typ := strings.ToLower(optimizer.ExprType(x.Args[0]).Name)
	var text string
	switch {
	case v.Kind == KindBytes || typ == "bytea":
		raw := v.BytesValue()
		if v.Kind != KindBytes {
			b, berr := byteaIn(v.StringValue(), 0)
			if berr != nil {
				return NullDatum, berr
			}
			raw = b
		}
		// pg_convert_from verifies the text (pg_verify_mbstr): no NUL byte.
		if i := bytes.IndexByte(raw, 0); i >= 0 {
			return NullDatum, &ExecError{Code: "22021", Message: `invalid byte sequence for encoding "UTF8": 0x00`}
		}
		conv, cerr := mb.DoEncodingConversion(raw, mb.PG_UTF8, mb.PG_UTF8, mb.BuiltinLookup)
		if cerr != nil {
			return NullDatum, &ExecError{Code: "22021", Message: cerr.Error()}
		}
		text = string(conv)
		typ = "text"
	default:
		text = v.StringValue()
	}

	res := itemType == ""
	if !res {
		switch jsonFirstTokenKind(text) {
		case '{':
			res = itemType == "OBJECT"
		case '[':
			res = itemType == "ARRAY"
		case 's':
			res = itemType == "SCALAR"
		}
	}
	if typ == "jsonb" {
		return NewBoolDatum(res), nil
	}
	if res && typ != "json" {
		res = validateJSONText(ctx, text) == nil
	}
	if res && unique {
		res = jsonEscapesDecodable(text) && jsonKeysUnique(text)
	}
	return NewBoolDatum(res), nil
}

// jsonFirstTokenKind is json_get_first_token's class of the first token:
// '{', '[', 's' for a scalar (string, number, true, false, null), 0 for
// anything else, which no item type matches.
func jsonFirstTokenKind(s string) byte {
	s = strings.TrimLeft(s, " \t\n\r")
	if s == "" {
		return 0
	}
	switch c := s[0]; {
	case c == '{' || c == '[':
		return c
	case c == '"' || c == '-' || c >= '0' && c <= '9':
		return 's'
	}
	for _, w := range []string{"true", "false", "null"} {
		if strings.HasPrefix(s, w) && (len(s) == len(w) || !jsonAlnum(s[len(w)])) {
			return 's'
		}
	}
	return 0
}

// jsonEscapesDecodable reports that every \u escape in the strings of the
// valid JSON text s can be de-escaped. json_validate checks unique keys with
// a lexer that de-escapes every string (need_escapes), and json_lex_string
// then refuses \u0000 ("unsupported Unicode escape sequence") and a
// surrogate that is not a high one followed at once by a low one, which
// makes IS JSON … WITH UNIQUE KEYS false. M0150-0151.
func jsonEscapesDecodable(s string) bool {
	inString := false
	pendingHigh := false // the previous escape was a high surrogate
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			if pendingHigh {
				return false
			}
			inString = false
			continue
		}
		if c != '\\' || i+1 >= len(s) {
			if pendingHigh {
				return false
			}
			continue
		}
		i++
		if s[i] != 'u' {
			if pendingHigh {
				return false
			}
			continue
		}
		if i+4 >= len(s) {
			return false
		}
		v, err := strconv.ParseUint(s[i+1:i+5], 16, 32)
		if err != nil {
			return false
		}
		i += 4
		switch {
		case v == 0:
			return false
		case v >= 0xD800 && v <= 0xDBFF:
			if pendingHigh {
				return false
			}
			pendingHigh = true
		case v >= 0xDC00 && v <= 0xDFFF:
			if !pendingHigh {
				return false
			}
			pendingHigh = false
		default:
			if pendingHigh {
				return false
			}
		}
	}
	return true
}

// jsonKeysUnique is json_validate's check_unique_keys pass over a valid JSON
// text: no object anywhere has the same (de-escaped) key twice.
func jsonKeysUnique(s string) bool {
	dec := newJSONTokens(s)
	type frame struct {
		keys    map[string]bool
		wantKey bool
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				if top != nil && top.keys != nil {
					top.wantKey = true
				}
				stack = append(stack, &frame{keys: map[string]bool{}, wantKey: true})
			case '[':
				if top != nil && top.keys != nil {
					top.wantKey = true
				}
				stack = append(stack, &frame{})
			default:
				stack = stack[:len(stack)-1]
			}
			continue
		case string:
			if top != nil && top.keys != nil && top.wantKey {
				if top.keys[t] {
					return false
				}
				top.keys[t] = true
				top.wantKey = false
				continue
			}
		}
		if top != nil && top.keys != nil {
			top.wantKey = true
		}
	}
}
