package postmaster

import (
	"reflect"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
)

// Bind-time parameter input (postgres.c exec_bind_message). PG converts each
// text-format parameter with its type's input function during Bind, so a bad
// value fails there, with bind_param_error_callback's CONTEXT ("unnamed
// portal parameter $2 = '1a'"), before Execute. The type is the one Parse
// declared (the Parse message's OIDs) or the one parse analysis gave the
// unknown parameter, such as an explicit $N::type cast. goopg's executor
// still converts at Execute; this check makes Bind fail first, as PG does.
// M0095-0004i4d.

// paramInputTypeOIDs maps the Parse message's declared parameter type OIDs
// for the types Bind validates.
var paramInputTypeOIDs = map[uint32]string{
	16: "bool", 20: "int8", 21: "int2", 23: "int4", 26: "oid", 114: "json",
	700: "float4", 701: "float8", 1700: "numeric", 2950: "uuid", 3802: "jsonb",
}

// bindParamTypes returns the input type per parameter number (1-based) for
// query: a declared OID first, else the first explicit $N::type cast.
// Parameters with neither, or of other types, are absent.
func bindParamTypes(query string, declared []uint32, casts map[int]string) map[int]string {
	if casts == nil && hasCast(query) {
		if stmts, err := parser.Parse(query); err == nil && len(stmts) == 1 {
			casts = castParamTypes(stmts[0], query)
		}
	}
	out := map[int]string{}
	for i, oid := range declared {
		if t, ok := paramInputTypeOIDs[oid]; ok {
			out[i+1] = t
		}
	}
	for n, t := range casts {
		if _, done := out[n]; !done {
			out[n] = t
		}
	}
	return out
}

func hasCast(query string) bool {
	return strings.Contains(query, "::") || containsFold(query, "cast")
}

// castParamTypes returns the types to which the statement casts parameters, by number.
func castParamTypes(stmt parser.Stmt, query string) map[int]string {
	out := map[int]string{}
	if !hasCast(query) {
		return out
	}
	seen := map[uintptr]bool{}
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Ptr, reflect.Interface:
			if v.IsNil() {
				return
			}
			if v.Kind() == reflect.Ptr {
				if seen[v.Pointer()] {
					return
				}
				seen[v.Pointer()] = true
				if c, ok := v.Interface().(*parser.CastExpr); ok {
					if p, ok := c.Operand.(*parser.ParamRef); ok {
						if _, done := out[p.Number]; !done {
							if t := executor.BindParamInputType(c.Type.Name); t != "" && len(c.Type.Schema) == 0 {
								out[p.Number] = t
							}
						}
					}
				}
			}
			walk(v.Elem())
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).IsExported() {
					walk(v.Field(i))
				}
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i))
			}
		}
	}
	walk(reflect.ValueOf(stmt))
	return out
}

// containsFold reports whether s has the word sub, in lower case, in any case.
func containsFold(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i]|0x20 == sub[0] && strings.EqualFold(s[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}

// bindParamContext is bind_param_error_callback's CONTEXT: the parameter
// value quoted and clipped to log_parameter_max_length_on_error bytes.
func bindParamContext(portalName string, n int, value string, maxLen int) string {
	q := quotedParamValue(value, maxLen)
	if portalName != "" {
		return "portal \"" + portalName + "\" parameter $" + strconv.Itoa(n) + " = " + q
	}
	return "unnamed portal parameter $" + strconv.Itoa(n) + " = " + q
}
