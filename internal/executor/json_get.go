package executor

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// The element at a path of a json or jsonb value (jsonfuncs.c get_worker,
// get_jsonb_path_all). It is cut out of the value's text: a json value keeps its
// spelling, and the text of a jsonb value is that of jsonb_out already.

// jsonStep is one step of a path. -> has an index for arrays only or a key for objects
// only, a path of text[] can have an element that is both.
type jsonStep struct {
	key            string
	index          int
	isKey, isIndex bool
}

func jsonPathSteps(path []string) []jsonStep {
	steps := make([]jsonStep, len(path))
	for i, p := range path {
		n, ok := pathIndex(p)
		steps[i] = jsonStep{key: p, isKey: true, index: n, isIndex: ok}
	}
	return steps
}

// jsonGet is the element of s at steps, as json, or as text.
func jsonGet(s string, steps []jsonStep, asText bool, pos int) (Datum, error) {
	if strings.Contains(s, `\u`) { // a value of type json can have escapes that stand for no character
		if l := (&jsonLexer{in: s, lineNo: 1, needEscapes: true}); l.parse() != jsonOK {
			err := jsonInputError(nil, s, true)
			err.Pos = pos
			return NullDatum, err
		}
	}
	g := jsonGetter{s: s}
	start := g.space(0)
	raw, found := g.get(start, steps)
	if g.bad {
		return NullDatum, &ExecError{Code: "22P02", Pos: pos, Message: "invalid input syntax for type json"}
	}
	switch {
	case !found || asText && raw == "null":
		return NullDatum, nil
	case asText && raw[0] == '"':
		return NewStringDatum(jsonUnquote(raw)), nil
	case len(steps) == 0 && raw[0] != '{' && raw[0] != '[': // get_scalar keeps the space before it
		raw = s[:start] + raw
	}
	return NewStringDatum(raw), nil
}

func jsonUnquote(raw string) string {
	if strings.IndexByte(raw, '\\') < 0 {
		return raw[1 : len(raw)-1]
	}
	var out string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return raw[1 : len(raw)-1]
	}
	return out
}

type jsonGetter struct {
	s   string
	bad bool // not the text of a json value
}

func (g *jsonGetter) space(i int) int {
	for i < len(g.s) && (g.s[i] == ' ' || g.s[i] == '\t' || g.s[i] == '\n' || g.s[i] == '\r') {
		i++
	}
	return i
}

// at is the byte at i, 0 behind the end.
func (g *jsonGetter) at(i int) byte {
	if i < len(g.s) {
		return g.s[i]
	}
	g.bad = true
	return 0
}

// skip is the end of the value that starts at i.
func (g *jsonGetter) skip(i int) int {
	start := i
	switch c := g.at(i); {
	case c == '"':
		for i++; i < len(g.s) && g.s[i] != '"'; i++ {
			if g.s[i] == '\\' {
				i++
			}
		}
		if i >= len(g.s) {
			g.bad = true
			return len(g.s)
		}
		return i + 1
	case c == '{' || c == '[':
		for depth := 0; i < len(g.s); {
			switch g.s[i] {
			case '"':
				i = g.skip(i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			i++
			if depth == 0 {
				return i
			}
		}
	case c == '-' || c >= '0' && c <= '9' || c == 't' || c == 'f' || c == 'n':
		for i < len(g.s) && !strings.ContainsRune(",]} \t\n\r:", rune(g.s[i])) {
			i++
		}
		if word := g.s[start:i]; c >= 'a' && word != "true" && word != "false" && word != "null" {
			g.bad = true
		}
		return i
	}
	g.bad = true
	return len(g.s)
}

// members calls f for the values of the object or array at i, until it returns false.
// raw is the key of a field.
func (g *jsonGetter) members(i int, f func(raw string, value int) (end int, more bool)) {
	closing, object := byte(']'), g.at(i) == '{'
	if object {
		closing = '}'
	}
	if i = g.space(i + 1); g.at(i) == closing {
		return
	}
	for !g.bad {
		raw := ""
		if object {
			if g.at(i) != '"' {
				g.bad = true
				return
			}
			end := g.skip(i)
			raw = g.s[i:end]
			if i = g.space(end); g.at(i) != ':' {
				g.bad = true
				return
			}
			i = g.space(i + 1)
		}
		end, more := f(raw, i)
		if !more {
			return
		}
		switch i = g.space(end); g.at(i) {
		case ',':
			i = g.space(i + 1)
		case closing:
			return
		default:
			g.bad = true
		}
	}
}

// get is the text of the element at steps of the value at i.
func (g *jsonGetter) get(i int, steps []jsonStep) (raw string, found bool) {
	if len(steps) == 0 {
		return g.s[min(i, len(g.s)):g.skip(i)], true
	}
	step := steps[0]
	switch g.at(i) {
	case '{':
		if !step.isKey {
			return "", false
		}
		g.members(i, func(key string, value int) (int, bool) {
			if jsonUnquote(key) == step.key { // of several fields with the key, the last one
				if r, ok := g.get(value, steps[1:]); ok {
					raw, found = r, true
				}
			}
			return g.skip(value), true
		})
	case '[':
		if !step.isIndex {
			return "", false
		}
		index := step.index
		if index < 0 {
			g.members(i, func(_ string, value int) (int, bool) {
				index++
				return g.skip(value), true
			})
		}
		if index < 0 {
			return "", false
		}
		n := 0
		g.members(i, func(_ string, value int) (int, bool) {
			if n == index {
				raw, found = g.get(value, steps[1:])
				return 0, false
			}
			n++
			return g.skip(value), true
		})
	default:
		g.skip(i)
	}
	return raw, found
}

// evalJSONBFetch is jsonb_get_element.
func evalJSONBFetch(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	base, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	null, path := base.IsNull(), make([]string, len(x.Args)-1)
	for i, a := range x.Args[1:] {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		switch {
		case d.IsNull():
			null = true
		case d.Kind == KindInt:
			path[i] = strconv.FormatInt(d.Int, 10)
		default:
			path[i] = d.StringValue()
		}
	}
	if null {
		return NullDatum, nil
	}
	return jsonGet(base.StringValue(), jsonPathSteps(path), false, x.Pos())
}

func isJSONArrow(op parser.OpCode) bool {
	return op == parser.OpJSONGet || op == parser.OpJSONGetText
}

// jsonbOperand says that the left operand of an arrow is jsonb and not json.
func jsonbOperand(x *optimizer.BinaryOp) bool {
	t := optimizer.ExprType(x.Left)
	return t.Name == "jsonb" && !t.IsArray
}

// jsonbScalarElement is an arrow without a result for a jsonb operand: a scalar
// is an array with one element inside (jsonb_array_element).
func jsonbScalarElement(op parser.OpCode, left, right Datum) Datum {
	if left.IsNull() || right.Kind != KindInt || right.Int != 0 && right.Int != -1 {
		return NullDatum
	}
	s := left.StringValue()
	if s == "" || s[0] == '{' || s[0] == '[' {
		return NullDatum
	}
	d, err := jsonGet(s, nil, op == parser.OpJSONGetText, 0)
	if err != nil {
		return NullDatum
	}
	return d
}
