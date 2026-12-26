package parsefunc

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// Each expectation is PostgreSQL 18.3's answer for the same functions.
func TestResolveFunction(t *testing.T) {
	cat := catalog.NewInMemory()
	create := func(name, params, ret string, proc bool) {
		r := &catalog.Routine{Name: name, Language: "sql", IsProcedure: proc, ReturnType: catalog.Type{Name: ret}}
		for _, p := range strings.Split(params, ", ") {
			if p == "" {
				continue
			}
			p, def, _ := strings.Cut(p, "=")
			f := strings.Fields(p) // [mode] name type
			mode := "i"
			if len(f) == 3 {
				mode, f = f[0], f[1:]
			}
			r.ArgModes = append(r.ArgModes, mode)
			r.ArgNames = append(r.ArgNames, strings.Trim(f[0], "-"))
			r.ArgTypes = append(r.ArgTypes, catalog.Type{Name: f[1]})
			r.ArgDefaults = append(r.ArgDefaults, def)
		}
		if _, err := cat.Routines().Create(r, false); err != nil {
			t.Fatal(err)
		}
	}
	create("fd", "a int4, b int4=2, c int4=3", "int4", false)
	create("h", "- int4", "int4", false)
	create("h", "- int4, - int4=1", "int8", false)
	create("f", "- int4", "text", false)
	create("f", "- int8", "bytea", false)
	create("fv", "v - int4[]", "int4", false)
	create("k", "- text, v - int4[]", "text", false)
	create("pp", "- anyelement", "anyelement", false)
	create("pa", "- anyelement, - anyarray", "anyarray", false)
	create("nn", "a text, b text", "int4", false)
	create("nn", "b text, a text, c int4=1", "int8", false)
	create("ac", "- anycompatible, - anycompatible", "anycompatible", false)
	create("acr", "- anycompatiblerange", "int4", false)
	create("nv", "x int4, v v int4[]", "int4", false)
	create("lower", "- int4", "text", false)
	create("pr", "- int4", "void", true)
	create("po", "a int4, o b text", "void", true)
	c := NewCatalog(cat)

	const (
		i4, i8, i2, unk, txt, num = Int4OID, 20, 21, UnknownOID, TextOID, NumericOID
		ia, ta                    = 1007, TextArrayOID
	)
	for _, tc := range []struct {
		call  string // name(names): V marks VARIADIC, CALL a procedure call
		types []uint32
		want  string // parameters, declared types, result; or the error
	}{
		{"fd(,c)", []uint32{i4, i4}, "[0 2 1] [23 23 23] 23"},
		{"fd(b,a)", []uint32{i4, i4}, "[1 0 2] [23 23 23] 23"},
		{"fd()", []uint32{i4}, "[0 1 2] [23 23 23] 23"},
		{"fd(x)", []uint32{i4}, "42883 function fd(x => integer) does not exist"},
		{"fd(,a)", []uint32{i4, i4}, "42883 function fd(integer, a => integer) does not exist"},
		{"fd(b)", []uint32{i4}, "42883 function fd(b => integer) does not exist"},
		{"h()", []uint32{i4}, "42725 function h(integer) is not unique"},
		{"h()", []uint32{i4, i4}, "[0 1] [23 23] 20"},
		{"f()", []uint32{i4}, "[0] [23] 25"},
		{"f()", []uint32{i8}, "[0] [20] 17"},
		{"f()", []uint32{i2}, "42725 function f(smallint) is not unique"},
		{"f()", []uint32{num}, "42883 function f(numeric) does not exist"},
		{"f()", []uint32{unk}, "42725 function f(unknown) is not unique"},
		{"fv()", nil, "42883 function fv() does not exist"},
		{"fv()", []uint32{i4, i2}, "[0 1] [23 23] 23 variadic 2"},
		{"fv(V)", []uint32{ia}, "[0] [1007] 23"},
		{"fv(V)", []uint32{unk}, "[0] [1007] 23"},
		{"k()", []uint32{unk, i4}, "[0 1] [25 23] 25 variadic 1"},
		{"pp()", []uint32{i8}, "[0] [2283] 20"},
		{"pp()", []uint32{unk}, "42804 could not determine polymorphic type because input has type unknown"},
		{"pa()", []uint32{unk, ia}, "[0 1] [23 2277] 1007"},
		{"pa()", []uint32{i4, ta}, "42883 function pa(integer, text[]) does not exist"},
		{"nn(a,b)", []uint32{unk, unk}, "42725 function nn(a => unknown, b => unknown) is not unique"},
		{"ac()", []uint32{i4, num}, "[0 1] [1700 1700] 1700"},
		{"ac()", []uint32{unk, unk}, "[0 1] [25 25] 25"},
		{"ac()", []uint32{i4, txt}, "42883 function ac(integer, text) does not exist"},
		{"acr()", []uint32{unk}, "42804 could not determine polymorphic type anycompatiblerange because input has type unknown"},
		{"nv(,v)", []uint32{i4, ia}, "42883 function nv(integer, v => integer[]) does not exist"},
		{"nv(,vV)", []uint32{i4, ia}, "[0 1] [23 1007] 23"},
		{"nv(v,xV)", []uint32{ia, i4}, "42883 function nv(v => integer[], x => integer) does not exist"},
		{"lower()", []uint32{i4}, "[0] [23] 25"},
		{"lower()", []uint32{unk}, "[0] [25] 25"},
		{"lower()", []uint32{BoolOID}, "42883 function lower(boolean) does not exist"},
		{"pr()", []uint32{i4}, "42809 pr(integer) is a procedure"},
		{"CALL pr()", []uint32{i4}, "[0] [23] 2249"},
		{"CALL f()", []uint32{i4}, "42809 f(integer) is not a procedure"},
		{"CALL po()", []uint32{i4, unk}, "[0 1] [23 25] 2249"},
		{"CALL po()", []uint32{i4}, "42883 procedure po(integer) does not exist"},
		{"CALL po(b,a)", []uint32{unk, i4}, "[1 0] [25 23] 2249"},
		{"nosuch(,,b)", []uint32{i4, unk, num}, "42883 function nosuch(integer, unknown, b => numeric) does not exist"},
		{"nosch.f()", []uint32{i4}, `3F000 schema "nosch" does not exist`},
		{"make_interval(days)", []uint32{i4}, "[3 0 1 2 4 5 6] [23 23 23 23 23 23 701] 1186"},
		{"count(a)", []uint32{i4}, "42883 function count(a => integer) does not exist"},
	} {
		s, call := strings.CutPrefix(tc.call, "CALL ")
		name, names, _ := strings.Cut(strings.TrimSuffix(s, ")"), "(")
		f := FuncName{Name: name, Call: call}
		if s, n, ok := strings.Cut(name, "."); ok {
			f.Schema, f.Name = s, n
		}
		names, f.Variadic = strings.CutSuffix(names, "V")
		for _, n := range strings.Split(names, ",") {
			if n != "" {
				f.ArgNames = append(f.ArgNames, n)
			}
		}
		args := make([]Arg, len(tc.types))
		for i, o := range tc.types {
			args[i] = Arg{Type: o, UnknownLiteral: o == unk}
		}
		fn, err := c.ResolveFunction(f, args)
		if err == nil {
			actual := append(append([]uint32(nil), tc.types...), fn.Declared[len(tc.types):]...)
			err = c.Enforce(fn, actual)
		}
		got := ""
		if err != nil {
			got = err.(*Error).Code + " " + err.Error()
		} else {
			got = fmt.Sprint(fn.Params, " ", fn.Declared, " ", fn.Result)
			if fn.NVArgs > 0 {
				got += fmt.Sprint(" variadic ", fn.NVArgs)
			}
		}
		if got != tc.want {
			t.Errorf("%s %v: %s\nwant %s", tc.call, tc.types, got, tc.want)
		}
	}
}
