package executor

import (
	"strings"
)

// json_each, json_array_elements, json_object_keys and their twins (jsonfuncs.c).

func init() {
	for _, typ := range []string{"json", "jsonb"} {
		for _, text := range []string{"", "_text"} {
			each, elements := typ+"_each"+text, typ+"_array_elements"+text
			builtinSRFFuncs[each] = func(_ *Context, args []Datum) ([]Row, error) {
				return jsonParts(args[0], text != "", func(kind byte) string {
					switch {
					case kind == '{':
						return ""
					case typ == "jsonb":
						return "cannot call " + each + " on a non-object"
					case kind == '[':
						return "cannot deconstruct an array as an object"
					}
					return "cannot deconstruct a scalar"
				})
			}
			builtinSRFFuncs[elements] = func(_ *Context, args []Datum) ([]Row, error) {
				return jsonParts(args[0], text != "", func(kind byte) string {
					switch {
					case kind == '[':
						return ""
					case typ == "jsonb" && kind == '{':
						return "cannot extract elements from an object"
					case typ == "jsonb":
						return "cannot extract elements from a scalar"
					case kind == '{':
						return "cannot call " + elements + " on a non-array"
					}
					return "cannot call " + elements + " on a scalar"
				})
			}
		}
		keys := typ + "_object_keys"
		builtinSRFFuncs[keys] = func(_ *Context, args []Datum) ([]Row, error) {
			rows, err := jsonParts(args[0], true, func(kind byte) string {
				switch kind {
				case '{':
					return ""
				case '[':
					return "cannot call " + keys + " on an array"
				}
				return "cannot call " + keys + " on a scalar"
			})
			for i := range rows {
				rows[i] = rows[i][:1]
			}
			return rows, err
		}
	}
}

// jsonParts gives a row for each field of an object (key, value) or each element of
// an array. refuse gives the error for the first character of a value of the wrong
// kind.
func jsonParts(d Datum, asText bool, refuse func(kind byte) string) ([]Row, error) {
	s := d.StringValue()
	if strings.Contains(s, `\u`) {
		if l := (&jsonLexer{in: s, lineNo: 1, needEscapes: true}); l.parse() != jsonOK {
			return nil, jsonInputError(nil, s, true)
		}
	}
	g := jsonGetter{s: s}
	start := g.space(0)
	kind := g.at(start)
	if msg := refuse(kind); msg != "" && !g.bad {
		return nil, &ExecError{Code: "22023", Message: msg}
	}
	var rows []Row
	g.members(start, func(key string, value int) (int, bool) {
		end := g.skip(value)
		raw := s[value:end]
		v := NewStringDatum(raw)
		switch {
		case asText && raw == "null":
			v = NullDatum
		case asText && raw != "" && raw[0] == '"':
			v = NewStringDatum(jsonUnquote(raw))
		}
		if kind == '{' {
			rows = append(rows, Row{NewStringDatum(jsonUnquote(key)), v})
		} else {
			rows = append(rows, Row{v})
		}
		return end, true
	})
	if g.bad {
		return nil, &ExecError{Code: "22P02", Message: "invalid input syntax for type json"}
	}
	return rows, nil
}
