package parser

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestQualifiedCharIsTheOneByteType: only the bare CHAR / CHARACTER keyword
// is bpchar with an implicit length of 1 (gram.y CharacterWithoutLength); a
// qualified name — pg_catalog.char, pg_catalog."char" — is a GenericType
// lookup of pg_type "char" and carries no typmod, and a typmod on the one-byte
// type is PG's typenameTypeMod error. goopg tells the two apart downstream by
// the typmod alone, so the qualified cast and column read as character(1).
// M0149-0001h1a37.
func TestQualifiedCharIsTheOneByteType(t *testing.T) {
	casts := []struct {
		sql     string
		typmods []int64
	}{
		{`select 'a'::pg_catalog."char"`, nil},
		{`select 'a'::pg_catalog.char`, nil},
		{`select cast('a' as pg_catalog."char")`, nil},
		{`select 'a'::"pg_catalog"."char"`, nil},
		{`select 'a'::"char"`, nil},
		{`select 'a'::char`, []int64{1}},
		{`select 'a'::character`, []int64{1}},
		{`select '{a}'::char[]`, []int64{1}},
		{`select '{a}'::"char"[]`, nil},
	}
	for _, c := range casts {
		st, err := Parse(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		ce, ok := st[0].(*SelectStmt).Targets[0].Expr.(*CastExpr)
		if !ok {
			t.Fatalf("%s: not a cast", c.sql)
		}
		if !slices.Equal(ce.Typmods, c.typmods) {
			t.Errorf("%s: typmods %v, want %v", c.sql, ce.Typmods, c.typmods)
		}
	}

	st, err := Parse(`create table t (a pg_catalog."char", b pg_catalog.char, c char, d "char")`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, col := range st[0].(*CreateTableStmt).Columns {
		got = append(got, fmt.Sprintf("%s:%v", col.Name, col.Type.Args))
	}
	if g := strings.Join(got, " "); g != "a:[] b:[] c:[1] d:[]" {
		t.Errorf("column typmods %q, want %q", g, "a:[] b:[] c:[1] d:[]")
	}

	for _, c := range []struct{ sql, msg string }{
		{`select 'abc'::"char"(3)`, `type modifier is not allowed for type "char"`},
		{`select 'abc'::pg_catalog.char(2)`, `type modifier is not allowed for type "pg_catalog.char"`},
		{`select cast('abc' as "char"(3))`, `type modifier is not allowed for type "char"`},
		{`create table t (a "char"(2))`, `type modifier is not allowed for type "char"`},
		{`create table t (a pg_catalog."char"(2)[])`, `type modifier is not allowed for type "pg_catalog.char[]"`},
	} {
		_, err := Parse(c.sql)
		if err == nil || err.Error() != c.msg {
			t.Errorf("%s: error %v, want %q", c.sql, err, c.msg)
		}
	}
}
