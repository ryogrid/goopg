package executor

import "strings"

// bindParamInputTypes are the built-in types whose input function
// BindParamInput runs at Bind. They need no catalog lookup and no
// session setting, so the check is safe without a session Context; the
// date/time types (DateStyle, TimeZone, IntervalStyle) are left to Execute.
// M0095-0004i4d.
var bindParamInputTypes = map[string]string{
	"int2": "int2", "smallint": "int2",
	"int4": "int4", "integer": "int4", "int": "int4",
	"int8": "int8", "bigint": "int8",
	"numeric": "numeric", "decimal": "numeric",
	"float4": "float4", "real": "float4",
	"float8": "float8", "double precision": "float8",
	"bool": "bool", "boolean": "bool",
	"uuid": "uuid", "oid": "oid",
	"json": "json", "jsonb": "jsonb",
}

// BindParamInputType returns the canonical name of a type whose input
// function Bind runs, or "" for any other type (left to Execute).
func BindParamInputType(name string) string {
	return bindParamInputTypes[strings.TrimSpace(name)]
}

// BindParamInput is exec_bind_message's OidInputFunctionCall for a
// text-format parameter: it runs typeName's input conversion on v and
// returns its value, or the input function's error (for example 22P02 "invalid
// input syntax for type smallint: \"1a\""), with no error position. typeName must
// come from BindParamInputType. The value is NULL if it is left to Execute.
// M0095-0004i4d.
func BindParamInput(ctx *Context, v, typeName string) (d Datum, err error) {
	defer func() {
		if r := recover(); r != nil {
			d, err = NullDatum, nil // the Execute-time cast still reports any problem
		}
	}()
	d, err = evalCast(NewStringDatum(v), typeName, 0, ctx)
	if ee, ok := err.(*ExecError); ok {
		ee.Pos = 0
	}
	return d, err
}
